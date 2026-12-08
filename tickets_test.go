package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type call struct {
	method, path, body string
	sudo               bool // made with the token that acts as the user
}

// fakeShotgrid serves just enough of the REST API for the ticket tools and
// records every request.
func fakeShotgrid(t *testing.T) *[]call {
	t.Helper()
	var mu sync.Mutex
	calls := &[]call{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/v1.1/auth/access_token" {
			token := "script"
			if strings.Contains(string(body), "sudo_as_login%3Ame%40studio.com") {
				token = "sudo"
			}
			io.WriteString(w, `{"access_token":"`+token+`","expires_in":600}`)
			return
		}
		*calls = append(*calls, call{r.Method, r.URL.Path, string(body), r.Header.Get("Authorization") == "Bearer sudo"})
		switch {
		case strings.HasSuffix(r.URL.Path, "/Project/_search"), strings.HasSuffix(r.URL.Path, "/projects/_search"):
			io.WriteString(w, `{"data":[{"id":1,"type":"Project"}]}`)
		case strings.HasSuffix(r.URL.Path, "/HumanUser/_search"):
			io.WriteString(w, `{"data":[{"id":89,"type":"HumanUser","attributes":{"name":"Me"}}]}`)
		case strings.HasSuffix(r.URL.Path, "/Ticket/_search"):
			io.WriteString(w, `{"data":[{"id":7,"type":"Ticket","attributes":{"title":"Broken"}}]}`)
		case strings.HasSuffix(r.URL.Path, "/Reply/_search"):
			io.WriteString(w, `{"data":[{"id":3,"type":"Reply","attributes":{"content":"the whole reply"}}]}`)
		case r.Method == http.MethodPost: // create
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"data":{"id":7,"type":"Ticket"}}`)
		case r.Method == http.MethodPut:
			io.WriteString(w, `{"data":{"id":7,"type":"Ticket"}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SG_SITE_URL", srv.URL)
	t.Setenv("SG_SCRIPT_NAME", "script")
	t.Setenv("SG_SCRIPT_KEY", "key")
	t.Setenv("SG_USER_LOGIN", "me@studio.com")
	t.Setenv("SG_TICKET_PROJECT_ID", "1181")
	sgOnce, sgClient, sgErr = sync.Once{}, nil, nil
	identity.me, identity.writer = nil, nil
	return calls
}

// writes returns the calls that change data.
func writes(calls []call) (out []call) {
	for _, c := range calls {
		if c.method != http.MethodGet && !strings.HasSuffix(c.path, "/_search") {
			out = append(out, c)
		}
	}
	return out
}

func run(t *testing.T, fn func(json.RawMessage) (string, bool), args string) string {
	t.Helper()
	out, isErr := fn(json.RawMessage(args))
	if isErr {
		t.Fatalf("%s: %s", args, out)
	}
	return out
}

func body(t *testing.T, c call) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(c.body), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCreateDefaultsProjectAndAssigneeAndWritesAsUser(t *testing.T) {
	calls := fakeShotgrid(t)
	run(t, handleTicketCreate, `{"title":"Broken","priority":3}`)
	w := writes(*calls)
	if len(w) != 1 || !w[0].sudo || w[0].path != "/api/v1.1/entity/Ticket" {
		t.Fatalf("writes %+v", w)
	}
	got, _ := json.Marshal(body(t, w[0]))
	want := `{"addressings_to":[{"id":89,"type":"HumanUser"}],"project":{"id":1181,"type":"Project"},"sg_priority":"3","title":"Broken"}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	for _, c := range *calls {
		if strings.HasSuffix(c.path, "/_search") && c.sudo {
			t.Errorf("read made with the sudo token: %s", c.path)
		}
	}
}

func TestCreateOverrides(t *testing.T) {
	calls := fakeShotgrid(t)
	run(t, handleTicketCreate, `{"title":"x","project_id":157,"assigned_to":[]}`)
	b := body(t, writes(*calls)[0])
	if b["project"].(map[string]any)["id"] != float64(157) || len(b["addressings_to"].([]any)) != 0 {
		t.Errorf("body %v", b)
	}
}

func TestUpdateSendsOnlyGivenFields(t *testing.T) {
	calls := fakeShotgrid(t)
	run(t, handleTicketUpdate, `{"ticket_id":7,"status":"res","due_date":""}`)
	w := writes(*calls)
	got, _ := json.Marshal(body(t, w[0]))
	if w[0].path != "/api/v1.1/entity/Ticket/7" || !w[0].sudo || string(got) != `{"sg_due_date":null,"sg_status_list":"res"}` {
		t.Errorf("%+v %s", w[0], got)
	}
}

func TestRejectedWritesTouchNothing(t *testing.T) {
	calls := fakeShotgrid(t)
	for _, tc := range []struct {
		fn   func(json.RawMessage) (string, bool)
		args string
	}{
		{handleTicketUpdate, `{"ticket_id":7,"sg_status_list":"res"}`}, // unknown argument
		{handleTicketUpdate, `{"ticket_id":7}`},
		{handleTicketUpdate, `{"ticket_id":7,"title":""}`},
		{handleTicketUpdate, `{"ticket_id":7,"project_id":2}`},
		{handleTicketUpdate, `{"ticket_id":7,"assigned_to":[{"type":"Shot","id":1}]}`},
		{handleTicketCreate, `{"description":"no title"}`},
		{handleTicketReply, `{"ticket_id":7,"content":"  "}`},
		{handleTicketReply, `{"ticket_id":7,"content":"hi","entity":{"type":"Shot","id":1}}`},
		{handleTicketDelete, `{"ticket_id":7,"title":"Something else"}`},
		{handleTicketDelete, `{"ticket_id":7}`},
	} {
		if out, isErr := tc.fn(json.RawMessage(tc.args)); !isErr {
			t.Errorf("%s accepted: %s", tc.args, out)
		}
	}
	if w := writes(*calls); len(w) != 0 {
		t.Errorf("writes %+v", w)
	}
}

func TestNoLoginMeansNoWrites(t *testing.T) {
	calls := fakeShotgrid(t)
	t.Setenv("SG_USER_LOGIN", "")
	for _, tc := range []struct {
		fn   func(json.RawMessage) (string, bool)
		args string
	}{
		{handleTicketCreate, `{"title":"x"}`},
		{handleTicketUpdate, `{"ticket_id":7,"status":"res"}`},
		{handleTicketReply, `{"ticket_id":7,"content":"hi"}`},
		{handleTicketDelete, `{"ticket_id":7,"title":"Broken"}`},
	} {
		if out, isErr := tc.fn(json.RawMessage(tc.args)); !isErr || !strings.Contains(out, "SG_USER_LOGIN") {
			t.Errorf("%s: %s", tc.args, out)
		}
	}
	if w := writes(*calls); len(w) != 0 {
		t.Errorf("writes %+v", w)
	}
	run(t, handleTicketList, `{}`) // reading still works
}

func TestReplyDeleteAndGet(t *testing.T) {
	calls := fakeShotgrid(t)
	run(t, handleTicketReply, `{"ticket_id":7,"content":"done"}`)
	run(t, handleTicketDelete, `{"ticket_id":7,"title":"Broken"}`)
	w := writes(*calls)
	if len(w) != 2 || !w[0].sudo || !w[1].sudo || w[0].path != "/api/v1.1/entity/Reply" ||
		w[1].method != http.MethodDelete || w[1].path != "/api/v1.1/entity/Ticket/7" {
		t.Fatalf("writes %+v", w)
	}
	if body(t, w[0])["entity"].(map[string]any)["type"] != "Ticket" {
		t.Errorf("reply body %s", w[0].body)
	}
	if out := run(t, handleTicketGet, `{"ticket_id":7}`); !strings.Contains(out, "the whole reply") {
		t.Error(out)
	}
}

func TestAttachStaysInsideExportDir(t *testing.T) {
	calls := fakeShotgrid(t)
	dir := t.TempDir()
	t.Setenv("SG_EXPORT_DIR", dir)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "../secret", secret, ".env", "link.txt", "missing.png"} {
		args, _ := json.Marshal(map[string]any{"ticket_id": 7, "filename": name})
		if out, isErr := handleTicketAttach(args); !isErr {
			t.Errorf("%q accepted: %s", name, out)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("calls %+v", *calls)
	}
}

func TestGuardHTTP(t *testing.T) {
	h := guardHTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	for _, tc := range []struct {
		origin, contentType string
		want                int
	}{
		{"", "application/json", 200},
		{"", "application/json; charset=utf-8", 200},
		{"http://localhost:6274", "application/json", 200},
		{"https://evil.example", "application/json", 403},
		{"null", "application/json", 403},
		{"", "text/plain", 415},
		{"", "", 415},
	} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.contentType != "" {
			r.Header.Set("Content-Type", tc.contentType)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Errorf("origin=%q type=%q: %d", tc.origin, tc.contentType, rec.Code)
		}
	}
}
