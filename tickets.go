package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	minimcp "github.com/rfletchr/MiniMCP"
	sg "github.com/rfletchr/ShotgunGo"
)

// The sg_ticket_* tools are the only ones that write to ShotGrid. Each names its
// entity type itself (Ticket, or a Reply/Attachment on a Ticket), so none of them
// can be pointed at anything else. That restriction lives here, not in ShotGrid:
// the token used for writing has the user's full permissions.
//
// Writes act as SG_USER_LOGIN (sudo_as_login); reads use the plain script login.

const defaultTicketLimit = 50

var (
	ticketListFields = []string{
		"title", "sg_status_list", "sg_priority", "sg_ticket_type", "sg_severity",
		"sg_due_date", "project", "addressings_to", "created_by", "updated_at",
	}
	ticketAllFields = append(slices.Clone(ticketListFields),
		"description", "addressings_cc", "created_at", "updated_by", "sg_estimate",
		"tickets", "tags", "attachments")
)

// ---------------------------------------------------------------------------
// Identity
// ---------------------------------------------------------------------------

// Successful lookups are cached; failures are retried on the next call.
var identity struct {
	sync.Mutex
	me     map[string]any // {type, id, name}
	writer *sg.Client
}

func userLogin() (string, error) {
	login := os.Getenv("SG_USER_LOGIN")
	if login == "" {
		return "", errors.New("SG_USER_LOGIN is not set: set it to your ShotGrid login to enable ticket writes and \"my tickets\"")
	}
	return login, nil
}

// currentUser returns an entity ref for the SG_USER_LOGIN person.
func currentUser(ctx context.Context) (map[string]any, error) {
	login, err := userLogin()
	if err != nil {
		return nil, err
	}
	identity.Lock()
	defer identity.Unlock()
	if identity.me != nil {
		return identity.me, nil
	}
	c, err := getClient()
	if err != nil {
		return nil, err
	}
	rows, _, err := findFlat(ctx, c, "HumanUser", []string{"name"}, sg.Filter("login", sg.Is, login), nil, 1, 1)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no HumanUser with login %q (SG_USER_LOGIN)", login)
	}
	identity.me = map[string]any{"type": "HumanUser", "id": rows[0]["id"], "name": rows[0]["name"]}
	return identity.me, nil
}

// writeClient returns the client that acts as SG_USER_LOGIN.
func writeClient() (*sg.Client, error) {
	login, err := userLogin()
	if err != nil {
		return nil, err
	}
	identity.Lock()
	defer identity.Unlock()
	if identity.writer == nil {
		identity.writer = sg.NewClient(os.Getenv("SG_SITE_URL"), os.Getenv("SG_SCRIPT_NAME"),
			os.Getenv("SG_SCRIPT_KEY"), sg.SudoAsLogin(login))
	}
	return identity.writer, nil
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// findFlat runs one page of a query and flattens the results.
func findFlat(ctx context.Context, c *sg.Client, entityType string, fields []string, cond sg.Condition, order []sg.OrderField, limit, page int) ([]map[string]any, bool, error) {
	opts := []sg.QueryOption{sg.Fields(fields...), sg.PageSize(limit)}
	if cond != nil {
		opts = append(opts, cond)
	}
	if len(order) > 0 {
		opts = append(opts, sg.Order(order...))
	}
	result, err := c.Find(entityType, opts...).Page(ctx, page)
	if err != nil {
		return nil, false, err
	}
	rows := make([]map[string]any, 0, len(result.Entities))
	for _, e := range result.Entities {
		var m map[string]any
		if err := e.Decode(&m); err != nil {
			return nil, false, err
		}
		rows = append(rows, flattenEntity(m))
	}
	return rows, result.HasNext(), nil
}

func fetchTicket(ctx context.Context, id int, fields []string) (map[string]any, error) {
	if id <= 0 {
		return nil, errors.New("ticket_id is required")
	}
	c, err := getClient()
	if err != nil {
		return nil, err
	}
	rows, _, err := findFlat(ctx, c, "Ticket", fields, sg.Filter("id", sg.Is, id), nil, 1, 1)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no ticket with id %d", id)
	}
	return rows[0], nil
}

// decodeArgs rejects unknown arguments, so a misnamed field is reported rather
// than silently dropped from a write.
func decodeArgs(args json.RawMessage, v any) error {
	if len(args) == 0 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func jsonResult(v any) (string, bool) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err.Error(), true
	}
	return string(data), false
}

// ---------------------------------------------------------------------------
// Field arguments -> ShotGrid fields
// ---------------------------------------------------------------------------

type argKind int

const (
	argText      argKind = iota // string; null or "" clears the field
	argNumber                   // integer; null clears
	argPeople                   // [{type: HumanUser|Group, id}]
	argTicketIDs                // [int] -> Ticket refs
	argTagIDs                   // [int] -> Tag refs
)

// ticketArgs maps tool argument names to Ticket fields. Only these are writable.
var ticketArgs = map[string]struct {
	field string
	kind  argKind
}{
	"title":              {"title", argText},
	"description":        {"description", argText},
	"status":             {"sg_status_list", argText},
	"type":               {"sg_ticket_type", argText},
	"priority":           {"sg_priority", argText},
	"severity":           {"sg_severity", argText},
	"due_date":           {"sg_due_date", argText},
	"estimate_minutes":   {"sg_estimate", argNumber},
	"assigned_to":        {"addressings_to", argPeople},
	"cc":                 {"addressings_cc", argPeople},
	"related_ticket_ids": {"tickets", argTicketIDs},
	"tag_ids":            {"tags", argTagIDs},
}

func convertArg(kind argKind, raw json.RawMessage) (any, error) {
	isNull := string(raw) == "null"
	switch kind {
	case argText:
		if isNull {
			return nil, nil
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			// priority is a list of "1".."5" and tends to arrive as a number
			var n int
			if json.Unmarshal(raw, &n) != nil {
				return nil, errors.New("must be a string")
			}
			s = strconv.Itoa(n)
		}
		if s == "" {
			return nil, nil
		}
		return s, nil
	case argNumber:
		var n *int
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, errors.New("must be a whole number")
		}
		if n == nil {
			return nil, nil
		}
		return *n, nil
	case argPeople:
		var people []struct {
			Type string `json:"type"`
			ID   int    `json:"id"`
		}
		if err := json.Unmarshal(raw, &people); err != nil || isNull {
			return nil, errors.New(`must be an array of {"type": "HumanUser"|"Group", "id": int}; [] clears it`)
		}
		refs := []map[string]any{}
		for _, p := range people {
			if (p.Type != "HumanUser" && p.Type != "Group") || p.ID <= 0 {
				return nil, errors.New(`each entry needs "type" HumanUser or Group and a positive "id"`)
			}
			refs = append(refs, sg.NewEntityRef(p.Type, p.ID))
		}
		return refs, nil
	default:
		var ids []int
		if err := json.Unmarshal(raw, &ids); err != nil || isNull {
			return nil, errors.New("must be an array of ids; [] clears it")
		}
		entityType := "Ticket"
		if kind == argTagIDs {
			entityType = "Tag"
		}
		refs := []map[string]any{}
		for _, id := range ids {
			refs = append(refs, sg.NewEntityRef(entityType, id))
		}
		return refs, nil
	}
}

// ticketFields converts the field arguments present in args. Names in skip are
// handled by the caller.
func ticketFields(args map[string]json.RawMessage, skip ...string) (map[string]any, error) {
	fields := map[string]any{}
	for name, raw := range args {
		if slices.Contains(skip, name) {
			continue
		}
		spec, ok := ticketArgs[name]
		if !ok {
			return nil, fmt.Errorf("unknown argument %q", name)
		}
		value, err := convertArg(spec.kind, raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if name == "title" && value == nil {
			return nil, errors.New("title cannot be empty")
		}
		fields[spec.field] = value
	}
	return fields, nil
}

// ---------------------------------------------------------------------------
// Read handlers
// ---------------------------------------------------------------------------

func handleTicketList(args json.RawMessage) (string, bool) {
	var p struct {
		AssignedToMe    bool     `json:"assigned_to_me"`
		CreatedByMe     bool     `json:"created_by_me"`
		IncludeResolved bool     `json:"include_resolved"`
		Status          []string `json:"status"`
		ProjectID       int      `json:"project_id"`
		Search          string   `json:"search"`
		Limit           int      `json:"limit"`
		Page            int      `json:"page"`
	}
	if err := decodeArgs(args, &p); err != nil {
		return err.Error(), true
	}
	if p.Limit <= 0 {
		p.Limit = defaultTicketLimit
	}
	if p.Page <= 0 {
		p.Page = 1
	}
	c, err := getClient()
	if err != nil {
		return err.Error(), true
	}
	ctx := context.Background()

	var me map[string]any
	if os.Getenv("SG_USER_LOGIN") != "" || p.AssignedToMe || p.CreatedByMe {
		if me, err = currentUser(ctx); err != nil {
			return err.Error(), true
		}
	}
	var conds []sg.Condition
	if p.AssignedToMe {
		conds = append(conds, sg.Filter("addressings_to", sg.Is, map[string]any{"type": "HumanUser", "id": me["id"]}))
	}
	if p.CreatedByMe {
		conds = append(conds, sg.Filter("created_by", sg.Is, map[string]any{"type": "HumanUser", "id": me["id"]}))
	}
	if len(p.Status) > 0 {
		conds = append(conds, sg.Filter("sg_status_list", sg.In, p.Status))
	} else if !p.IncludeResolved {
		conds = append(conds, sg.Filter("sg_status_list", sg.IsNot, "res"))
	}
	if p.ProjectID != 0 {
		conds = append(conds, sg.Filter("project", sg.Is, sg.NewEntityRef("Project", p.ProjectID)))
	}
	if p.Search != "" {
		conds = append(conds, sg.Filter("title", sg.Contains, p.Search))
	}
	var cond sg.Condition
	if len(conds) == 1 {
		cond = conds[0]
	} else if len(conds) > 1 {
		cond = sg.And(conds...)
	}

	order := []sg.OrderField{{Field: "updated_at", Direction: sg.Desc}}
	rows, hasNext, err := findFlat(ctx, c, "Ticket", ticketListFields, cond, order, p.Limit, p.Page)
	if err != nil {
		return err.Error(), true
	}
	out := map[string]any{"data": rows, "has_next": hasNext}
	if me != nil {
		out["me"] = me
	}
	return jsonResult(out)
}

func handleTicketGet(args json.RawMessage) (string, bool) {
	var p struct {
		TicketID int `json:"ticket_id"`
	}
	if err := decodeArgs(args, &p); err != nil {
		return err.Error(), true
	}
	ctx := context.Background()
	ticket, err := fetchTicket(ctx, p.TicketID, ticketAllFields)
	if err != nil {
		return err.Error(), true
	}
	c, err := getClient()
	if err != nil {
		return err.Error(), true
	}

	// Ticket.replies only carries truncated names, so read the Reply records.
	opts := []sg.QueryOption{
		sg.Fields("content", "user", "created_at"),
		sg.Filter("entity", sg.Is, sg.NewEntityRef("Ticket", p.TicketID)),
		sg.Order(sg.OrderField{Field: "created_at", Direction: sg.Asc}),
	}
	replies := []map[string]any{}
	for e, err := range c.Find("Reply", opts...).Iter(ctx) {
		if err != nil {
			return err.Error(), true
		}
		var m map[string]any
		if err := e.Decode(&m); err != nil {
			return err.Error(), true
		}
		replies = append(replies, flattenEntity(m))
	}
	ticket["replies"] = replies
	return jsonResult(ticket)
}

// ---------------------------------------------------------------------------
// Write handlers
// ---------------------------------------------------------------------------

func handleTicketCreate(args json.RawMessage) (string, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(args, &raw); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	fields, err := ticketFields(raw, "project_id")
	if err != nil {
		return err.Error(), true
	}
	if fields["title"] == nil {
		return "title is required", true
	}

	projectID := 0
	if v, ok := raw["project_id"]; ok {
		if err := json.Unmarshal(v, &projectID); err != nil {
			return "project_id must be a number", true
		}
	}
	if projectID == 0 {
		projectID, _ = strconv.Atoi(os.Getenv("SG_TICKET_PROJECT_ID"))
	}
	if projectID <= 0 {
		return "project_id is required (no valid SG_TICKET_PROJECT_ID default is set)", true
	}
	fields["project"] = sg.NewEntityRef("Project", projectID)

	w, err := writeClient()
	if err != nil {
		return err.Error(), true
	}
	ctx := context.Background()
	if _, ok := raw["assigned_to"]; !ok {
		me, err := currentUser(ctx)
		if err != nil {
			return err.Error(), true
		}
		fields["addressings_to"] = []map[string]any{{"type": "HumanUser", "id": me["id"]}}
	}
	created, err := w.Create(ctx, "Ticket", fields)
	if err != nil {
		return err.Error(), true
	}
	return writtenTicket(ctx, created.ID, "created")
}

func handleTicketUpdate(args json.RawMessage) (string, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(args, &raw); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	var id int
	if err := json.Unmarshal(raw["ticket_id"], &id); err != nil || id <= 0 {
		return "ticket_id is required", true
	}
	fields, err := ticketFields(raw, "ticket_id")
	if err != nil {
		return err.Error(), true
	}
	if len(fields) == 0 {
		return "nothing to update: pass at least one field", true
	}
	w, err := writeClient()
	if err != nil {
		return err.Error(), true
	}
	ctx := context.Background()
	if _, err := w.Update(ctx, "Ticket", id, fields); err != nil {
		return err.Error(), true
	}
	return writtenTicket(ctx, id, "updated")
}

// writtenTicket reports a successful write. A failed re-read must not look like
// a failed write, or the caller may repeat it.
func writtenTicket(ctx context.Context, id int, action string) (string, bool) {
	ticket, err := fetchTicket(ctx, id, ticketAllFields)
	if err != nil {
		return fmt.Sprintf("ticket %d was %s, but reading it back failed: %v", id, action, err), false
	}
	return jsonResult(ticket)
}

func handleTicketReply(args json.RawMessage) (string, bool) {
	var p struct {
		TicketID int    `json:"ticket_id"`
		Content  string `json:"content"`
	}
	if err := decodeArgs(args, &p); err != nil {
		return err.Error(), true
	}
	if strings.TrimSpace(p.Content) == "" {
		return "content is required", true
	}
	w, err := writeClient()
	if err != nil {
		return err.Error(), true
	}
	ctx := context.Background()
	if _, err := fetchTicket(ctx, p.TicketID, []string{"title"}); err != nil {
		return err.Error(), true
	}
	reply, err := w.Create(ctx, "Reply", map[string]any{
		"entity":  sg.NewEntityRef("Ticket", p.TicketID),
		"content": p.Content,
	})
	if err != nil {
		return err.Error(), true
	}
	return jsonResult(map[string]any{"type": "Reply", "id": reply.ID, "ticket_id": p.TicketID})
}

func handleTicketDelete(args json.RawMessage) (string, bool) {
	var p struct {
		TicketID int    `json:"ticket_id"`
		Title    string `json:"title"`
	}
	if err := decodeArgs(args, &p); err != nil {
		return err.Error(), true
	}
	w, err := writeClient()
	if err != nil {
		return err.Error(), true
	}
	ctx := context.Background()
	ticket, err := fetchTicket(ctx, p.TicketID, []string{"title"})
	if err != nil {
		return err.Error(), true
	}
	if title, _ := ticket["title"].(string); title != p.Title {
		return fmt.Sprintf("not deleted: ticket %d is titled %q, not %q", p.TicketID, title, p.Title), true
	}
	if err := w.Delete(ctx, "Ticket", p.TicketID); err != nil {
		return err.Error(), true
	}
	return jsonResult(map[string]any{"deleted": p.TicketID, "title": p.Title})
}

// ---------------------------------------------------------------------------
// Attachments — files are exchanged through the export directory only, so the
// tools cannot read or write anywhere else on the server.
// ---------------------------------------------------------------------------

func plainFileName(name string) error {
	if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return errors.New("filename must be a plain file name (no directories, not hidden) in the server's export directory")
	}
	return nil
}

func handleTicketAttach(args json.RawMessage) (string, bool) {
	var p struct {
		TicketID int    `json:"ticket_id"`
		Filename string `json:"filename"`
	}
	if err := decodeArgs(args, &p); err != nil {
		return err.Error(), true
	}
	if err := plainFileName(p.Filename); err != nil {
		return err.Error(), true
	}
	// os.Root also refuses symlinks that lead outside the directory.
	root, err := os.OpenRoot(exportDir())
	if err != nil {
		return fmt.Sprintf("export directory %s is not available: %v", exportDir(), err), true
	}
	defer root.Close()
	info, err := root.Stat(p.Filename)
	if err != nil {
		return fmt.Sprintf("cannot read %s from the export directory: %v", p.Filename, err), true
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return p.Filename + " must be a non-empty regular file", true
	}
	f, err := root.Open(p.Filename)
	if err != nil {
		return err.Error(), true
	}
	defer f.Close()

	w, err := writeClient()
	if err != nil {
		return err.Error(), true
	}
	ctx := context.Background()
	if _, err := fetchTicket(ctx, p.TicketID, []string{"title"}); err != nil {
		return err.Error(), true
	}
	contentType := mime.TypeByExtension(filepath.Ext(p.Filename))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if err := w.Upload(ctx, "Ticket", p.TicketID, "attachments", p.Filename, contentType, f, info.Size()); err != nil {
		return err.Error(), true
	}
	return jsonResult(map[string]any{"ticket_id": p.TicketID, "attached": p.Filename, "bytes": info.Size()})
}

func handleTicketDownload(args json.RawMessage) (string, bool) {
	var p struct {
		AttachmentID int `json:"attachment_id"`
	}
	if err := decodeArgs(args, &p); err != nil {
		return err.Error(), true
	}
	if p.AttachmentID <= 0 {
		return "attachment_id is required (see attachments in sg_ticket_get)", true
	}
	c, err := getClient()
	if err != nil {
		return err.Error(), true
	}
	ctx := context.Background()
	rows, _, err := findFlat(ctx, c, "Attachment", []string{"this_file", "attachment_links"},
		sg.Filter("id", sg.Is, p.AttachmentID), nil, 1, 1)
	if err != nil {
		return err.Error(), true
	}
	if len(rows) == 0 {
		return fmt.Sprintf("no attachment with id %d", p.AttachmentID), true
	}

	ticketID := 0
	links, _ := rows[0]["attachment_links"].([]any)
	for _, l := range links {
		if m, ok := l.(map[string]any); ok && m["type"] == "Ticket" {
			id, _ := m["id"].(float64)
			ticketID = int(id)
			break
		}
	}
	if ticketID == 0 {
		return fmt.Sprintf("attachment %d does not belong to a ticket", p.AttachmentID), true
	}
	file, _ := rows[0]["this_file"].(map[string]any)
	if file["link_type"] != "upload" {
		return jsonResult(map[string]any{"not_downloadable": "this attachment is a link, not an uploaded file", "this_file": file})
	}
	original, _ := file["name"].(string)
	original = filepath.Base(strings.ReplaceAll(original, `\`, "/"))
	name := fmt.Sprintf("ticket%d_%d_%s", ticketID, p.AttachmentID, original)

	dst := filepath.Join(exportDir(), name)
	if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
		err = downloadTo(dst, func(w io.Writer) error {
			return c.Download(ctx, "Attachment", p.AttachmentID, "this_file", w)
		})
		if err != nil {
			return err.Error(), true
		}
	} else if err != nil {
		return err.Error(), true
	}
	out := map[string]any{"path": dst}
	if host := os.Getenv("SG_EXPORT_HOST_DIR"); host != "" {
		out["host_path"] = filepath.Join(host, name)
	}
	return jsonResult(out)
}

// downloadTo writes dst via a temp file, so a failed download leaves nothing behind.
func downloadTo(dst string, fetch func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".sgdownload-*.tmp")
	if err != nil {
		return fmt.Errorf("export directory is not available: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op once committed
	defer tmp.Close()
	if err := fetch(tmp); err != nil {
		return err
	}
	if err := tmp.Chmod(exportFileMode); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return commitExport(tmp.Name(), dst, false)
}

// ---------------------------------------------------------------------------
// Registration
// ---------------------------------------------------------------------------

func addTicketTools(s *minimcp.Server) {
	number := func(desc string) *minimcp.Schema { return &minimcp.Schema{Type: "number", Description: desc} }
	text := func(desc string) *minimcp.Schema { return &minimcp.Schema{Type: "string", Description: desc} }
	flag := func(desc string) *minimcp.Schema { return &minimcp.Schema{Type: "boolean", Description: desc} }
	list := func(desc, itemType string) *minimcp.Schema {
		return &minimcp.Schema{Type: "array", Description: desc, Items: &minimcp.Schema{Type: itemType}}
	}
	add := func(name, desc string, props minimcp.Properties, required []string, fn minimcp.ToolFunc) {
		s.AddTool(minimcp.Tool{
			Name:        name,
			Description: desc,
			InputSchema: &minimcp.Schema{Type: "object", Properties: props, Required: required},
		}, fn)
	}
	// editable returns the writable ticket fields shared by create and update.
	editable := func(extra minimcp.Properties) minimcp.Properties {
		props := minimcp.Properties{
			"title":              text("Short summary"),
			"description":        text("Full description (GitHub Flavored Markdown)"),
			"status":             text("Status code: wtg, opn, ip, rev or res (resolved). Codes can differ per project."),
			"type":               text("Value of the type list; see sg_schema(\"Ticket\", [\"sg_ticket_type\"])"),
			"priority":           text("1 to 5"),
			"severity":           text("Value of the severity list; see sg_schema(\"Ticket\", [\"sg_severity\"])"),
			"due_date":           text("YYYY-MM-DD"),
			"estimate_minutes":   number("Estimate in minutes"),
			"assigned_to":        list(`People or groups, e.g. [{"type":"HumanUser","id":89}]. Replaces the whole list.`, "object"),
			"cc":                 list(`Same shape as assigned_to. Replaces the whole list.`, "object"),
			"related_ticket_ids": list("Ids of related tickets. Replaces the whole list.", "number"),
			"tag_ids":            list("Ids of existing Tag records. Replaces the whole list.", "number"),
		}
		for k, v := range extra {
			props[k] = v
		}
		return props
	}

	add("sg_ticket_list",
		"List tickets, most recently updated first. Resolved tickets are left out unless asked for. The result includes `me` (the user ticket writes are made as) when configured.",
		minimcp.Properties{
			"assigned_to_me":   flag("Only tickets assigned to the user directly"),
			"created_by_me":    flag("Only tickets the user created"),
			"include_resolved": flag("Include resolved tickets (ignored when status is given)"),
			"status":           list("Only these status codes", "string"),
			"project_id":       number("Only this project (default: all projects)"),
			"search":           text("Only titles containing this text"),
			"limit":            number("Max tickets (default 50)"),
			"page":             number("Page number, 1-indexed"),
		}, nil, handleTicketList)

	add("sg_ticket_get",
		"Read one ticket in full: every field, the whole reply thread with untruncated text, and the attachment list.",
		minimcp.Properties{"ticket_id": number("Ticket id")},
		[]string{"ticket_id"}, handleTicketGet)

	add("sg_ticket_create",
		"WRITES to ShotGrid, as the user: create a ticket. It goes to the default ticket project unless project_id is given, and is assigned to the user unless assigned_to is given ([] for nobody).",
		editable(minimcp.Properties{"project_id": number("Project to create it in")}),
		[]string{"title"}, handleTicketCreate)

	add("sg_ticket_update",
		"WRITES to ShotGrid, as the user: change fields of a ticket. Only the fields passed are changed; pass null or \"\" to clear a text field. List fields are replaced, so read the ticket first when adding to one. Resolve a ticket with status \"res\".",
		editable(minimcp.Properties{"ticket_id": number("Ticket id")}),
		[]string{"ticket_id"}, handleTicketUpdate)

	add("sg_ticket_reply",
		"WRITES to ShotGrid, as the user: post a reply on a ticket's thread. Other people on the ticket can see it.",
		minimcp.Properties{"ticket_id": number("Ticket id"), "content": text("Reply text (GitHub Flavored Markdown)")},
		[]string{"ticket_id", "content"}, handleTicketReply)

	add("sg_ticket_delete",
		"DELETES a ticket, as the user. Only on an explicit request to delete; to close a finished ticket set its status to res instead. title must match the ticket's current title exactly.",
		minimcp.Properties{"ticket_id": number("Ticket id"), "title": text("The ticket's current title, as a check against deleting the wrong one")},
		[]string{"ticket_id", "title"}, handleTicketDelete)

	add("sg_ticket_attach",
		"WRITES to ShotGrid, as the user: upload a file to a ticket. The file must already be in the server's export directory (SG_EXPORT_HOST_DIR on the host when running in Docker); copy it there first.",
		minimcp.Properties{"ticket_id": number("Ticket id"), "filename": text("Plain file name inside the export directory")},
		[]string{"ticket_id", "filename"}, handleTicketAttach)

	add("sg_ticket_download",
		"Download a ticket attachment into the server's export directory and return its path.",
		minimcp.Properties{"attachment_id": number("Attachment id from sg_ticket_get")},
		[]string{"attachment_id"}, handleTicketDownload)
}
