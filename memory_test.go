package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMemoryNoteInjection(t *testing.T) {
	old := mem
	defer func() { mem = old }()
	m := &Memory{dir: t.TempDir()}
	m.nb = notebook{Sections: map[string][]string{
		"core":  {"Maya is 6 years old"},
		"loves": {"llamas (they hum)"},
	}}
	m.names = []string{"Maya"}
	mem = m

	body := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "You are Vector."},
		map[string]any{"role": "user", "content": "hi"},
	}}
	injectMemoryNote(body)
	sys := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	for _, want := range []string{"<memory_notebook>", "Maya", "llamas (they hum)", "who she is", "</memory_notebook>"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt missing %q:\n%s", want, sys)
		}
	}
	// idempotent
	injectMemoryNote(body)
	sys2 := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Count(sys2, "<memory_notebook>") != 1 {
		t.Error("memory block must not be injected twice")
	}
}

func TestExtractUserText(t *testing.T) {
	body := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "answer"},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "latest "}, map[string]any{"type": "text", "text": "question"}}},
	}}
	if got := extractUserText(body); got != "latest question" {
		t.Errorf("got %q", got)
	}
}

func TestParseNotebook(t *testing.T) {
	cases := map[string]struct {
		in    string
		facts int
		check func(notebook) bool
	}{
		"plain": {`{"core":["Maya is 6"],"loves":["llamas"]}`, 2,
			func(nb notebook) bool { return nb.Sections["core"][0] == "Maya is 6" }},
		"fenced": {"```json\n{\"loves\":[\"a\",\"b\"]}\n```", 2,
			func(nb notebook) bool { return len(nb.Sections["loves"]) == 2 }},
		"prose": {"Sure! Here it is:\n{\"us\":[\"the boop joke\"]}\nHope that helps.", 1,
			func(nb notebook) bool { return nb.Sections["us"][0] == "the boop joke" }},
		"garbage": {`not json`, 0, func(nb notebook) bool { return true }},
		// unknown section keys must be folded into "life", not lost
		"unknown key": {`{"hobbies":["dinosaurs"]}`, 1,
			func(nb notebook) bool {
				return len(nb.Sections["hobbies"]) == 0 && nb.Sections["life"][0] == "dinosaurs"
			}},
	}
	for name, c := range cases {
		nb := parseNotebook(c.in)
		if nb.total() != c.facts {
			t.Errorf("%s: got %d facts from %q", name, nb.total(), c.in)
			continue
		}
		if !c.check(nb) {
			t.Errorf("%s: content check failed for %q", name, c.in)
		}
	}
}

func TestNotebookEnforceCaps(t *testing.T) {
	var many []string
	for i := 0; i < 60; i++ {
		many = append(many, "fact")
	}
	many = append(many, strings.Repeat("x", 250)) // over length -> dropped
	nb := notebook{Sections: map[string][]string{"loves": many, "core": many}}
	out := nb.enforce()
	if got := len(out.Sections["loves"]); got != 25 {
		t.Errorf("loves cap: got %d, want 25", got)
	}
	if got := len(out.Sections["core"]); got != 20 {
		t.Errorf("core cap: got %d, want 20", got)
	}
}

func TestLegacyProfileMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := `["Maya is six years old","has an orange cat"]`
	os.WriteFile(filepath.Join(dir, "profile.json"), []byte(legacy), 0o644)

	old := mem
	defer func() { mem = old }()
	m := &Memory{dir: dir}
	m.Load()
	defer close(m.consolQueue)

	if len(m.nb.Sections["life"]) != 2 {
		t.Fatalf("legacy facts not migrated into life: %+v", m.nb.Sections)
	}
	// saved back as structured object
	b, _ := os.ReadFile(filepath.Join(dir, "profile.json"))
	if !strings.Contains(string(b), `"life"`) {
		t.Error("migrated profile not persisted")
	}
}

func TestDecideFire(t *testing.T) {
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.Local)
	lastAsk := now.Add(-time.Hour)
	lastFire := now.Add(-2 * time.Hour)

	ok, _ := decide(now, true, 9*60, 20*60, 30*time.Minute, 40*time.Minute, 8, lastAsk, lastFire, 0)
	if !ok {
		t.Error("should fire when idle in window")
	}
	if ok, why := decide(now, false, 9*60, 20*60, 30*time.Minute, 40*time.Minute, 8, lastAsk, lastFire, 0); ok {
		t.Error("disabled must not fire")
	} else if why == "" {
		t.Error("why missing")
	}
	if ok, _ := decide(now, true, 9*60, 20*60, 30*time.Minute, 40*time.Minute, 8, now.Add(-5*time.Minute), lastFire, 0); ok {
		t.Error("recent conversation must suppress")
	}
	if ok, _ := decide(now, true, 9*60, 20*60, 30*time.Minute, 40*time.Minute, 8, lastAsk, now.Add(-10*time.Minute), 0); ok {
		t.Error("recent fire must suppress")
	}
	if ok, _ := decide(now, true, 9*60, 20*60, 30*time.Minute, 40*time.Minute, 8, lastAsk, lastFire, 8); ok {
		t.Error("daily cap must suppress")
	}
	evening := now.Add(6 * time.Hour)
	if ok, _ := decide(evening, true, 9*60, 20*60, 30*time.Minute, 40*time.Minute, 8, lastAsk, lastFire, 0); ok {
		t.Error("21:00 outside window must suppress")
	}
}

func TestHistoryRotation(t *testing.T) {
	m := &Memory{dir: t.TempDir()}
	// small file: untouched
	small := strings.Repeat(`{"user":"a","bot":"b"}`+"\n", 10)
	os.WriteFile(filepath.Join(m.dir, "history.jsonl"), []byte(small), 0o644)
	m.rotateHistory()
	if b, _ := os.ReadFile(filepath.Join(m.dir, "history.jsonl")); strings.Count(string(b), "\n") != 10 {
		t.Error("small history must not rotate")
	}
	// big file: rotate to historyKeepLines
	var sb strings.Builder
	line := `{"user":"u` + strings.Repeat("x", 700) + `","bot":"b"}` + "\n"
	for i := 0; i < historyKeepLines+500; i++ {
		sb.WriteString(line)
	}
	os.WriteFile(filepath.Join(m.dir, "history.jsonl"), []byte(sb.String()), 0o644)
	m.rotateHistory()
	b, _ := os.ReadFile(filepath.Join(m.dir, "history.jsonl"))
	if got := strings.Count(string(b), "\n"); got != historyKeepLines {
		t.Errorf("after rotation want %d lines, got %d", historyKeepLines, got)
	}
}

func TestSpeechDurationSane(t *testing.T) {
	if d := speechDuration("Hi!"); d < time.Second || d > 30*time.Second {
		t.Errorf("odd duration %v", d)
	}
	long := strings.Repeat("word ", 500)
	if d := speechDuration(long); d != 30*time.Second {
		t.Errorf("must cap at 30s, got %v", d)
	}
}
