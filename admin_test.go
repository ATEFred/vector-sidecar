package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func withTestMem(t *testing.T) *Memory {
	t.Helper()
	old := mem
	m := &Memory{dir: t.TempDir()}
	m.nb = newNotebook()
	mem = m
	t.Cleanup(func() { mem = old })
	return m
}

func TestAdminAuth(t *testing.T) {
	withTestMem(t)
	oldTok := adminToken
	defer func() { adminToken = oldTok }()
	adminToken = "s3cret"
	mux := adminMux()

	// the static page must load WITHOUT a token (it hosts the token prompt)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Memory Console") {
		t.Errorf("page without token: %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/memories", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: got %d, want 401", rec.Code)
	}

	req.Header.Set("X-Admin-Token", "s3cret")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("header token: got %d, want 200", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/memories?token=s3cret", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("query token (backup download): got %d, want 200", rec.Code)
	}
}

func TestAdminEditNotebook(t *testing.T) {
	m := withTestMem(t)
	oldTok := adminToken
	defer func() { adminToken = oldTok }()
	adminToken = ""

	var over []string
	for i := 0; i < 40; i++ {
		over = append(over, "x")
	}
	body, _ := json.Marshal(map[string][]string{
		"core":  {"Maya is 6"},
		"loves": over,
		"hacks": {"should be dropped"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/memories", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	adminMux().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	if len(m.nb.Sections["core"]) != 1 || m.nb.Sections["core"][0] != "Maya is 6" {
		t.Errorf("core not saved: %+v", m.nb.Sections["core"])
	}
	if len(m.nb.Sections["loves"]) != 25 {
		t.Errorf("cap not enforced on edit: %d", len(m.nb.Sections["loves"]))
	}
	if _, bad := m.nb.Sections["hacks"]; bad {
		t.Error("unknown section must be dropped")
	}
}

func TestAdminBackupRestoreRoundTrip(t *testing.T) {
	m := withTestMem(t)
	adminToken = ""
	mux := adminMux()

	// seed
	m.nb.Sections["core"] = []string{"Name is Ada"}
	m.nb.Sections["stories"] = []string{"Dec 2026: first word 'beep'"}
	m.Record("hello vector", "hello!")

	// backup
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/backup", nil))
	var b bundle
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("backup not valid json: %v", err)
	}
	if len(b.Profile["core"]) != 1 || len(b.History) != 1 {
		t.Fatalf("backup incomplete: %+v", b)
	}

	// wipe
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/clear", nil))
	if m.nb.total() != 0 {
		t.Fatal("clear failed")
	}

	// restore
	body, _ := json.Marshal(b)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/restore", strings.NewReader(string(body))))
	if rec.Code != 200 {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body.String())
	}
	if m.nb.Sections["core"][0] != "Name is Ada" || m.nb.Sections["stories"][0] != "Dec 2026: first word 'beep'" {
		t.Errorf("notebook not restored: %+v", m.nb.Sections)
	}
	if _, lines := m.HistoryStats(); lines != 1 {
		t.Errorf("transcript not restored: %d lines", lines)
	}
}

func TestAdminClearHistoryKeepsNotebook(t *testing.T) {
	m := withTestMem(t)
	m.nb.Sections["core"] = []string{"keeper"}
	m.Record("a", "b")
	if _, lines := m.HistoryStats(); lines != 1 {
		t.Fatalf("precondition: transcript missing")
	}
	m.ClearHistory()
	if _, lines := m.HistoryStats(); lines != 0 {
		t.Error("transcript not wiped")
	}
	if m.nb.Sections["core"][0] != "keeper" {
		t.Error("notebook must survive transcript wipe")
	}
}
