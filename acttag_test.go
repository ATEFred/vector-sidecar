package main

import (
	"strings"
	"testing"
)

func TestActTagExtract(t *testing.T) {
	clean, ids := actTagIDs("[act:spin] Sure, watch this!")
	if len(ids) != 1 || ids[0] != "spin" {
		t.Fatalf("leading tag not extracted: %v", ids)
	}
	if clean != "Sure, watch this!" {
		t.Errorf("speech not cleaned: %q", clean)
	}

	// unknown ids are swallowed silently, known ones still fire
	clean, ids = actTagIDs("Okay [act:fly] [act:dance], dancing!")
	if len(ids) != 1 || ids[0] != "dance" {
		t.Errorf("unknown id must be ignored, known kept: %v", ids)
	}
	if strings.Contains(clean, "act:") || strings.Contains(clean, "fly") {
		t.Errorf("tag leaked into speech: %q", clean)
	}

	// case-insensitive, tag-only emission cleans to empty
	clean, ids = actTagIDs("[ACT:turn_around]")
	if len(ids) != 1 || ids[0] != "turn_around" || clean != "" {
		t.Errorf("tag-only: ids=%v clean=%q", ids, clean)
	}

	// a stream that died mid-tag must never speak brackets
	if got := trimPartialActTag("You got it [act:"); got != "You got it" {
		t.Errorf("partial tag not trimmed: %q", got)
	}
	if got := trimPartialActTag("[ is a bracket in normal text"); got != "[ is a bracket in normal text" {
		t.Errorf("normal bracket trimmed: %q", got)
	}
}

func TestActNoteInjectSingle(t *testing.T) {
	body := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "You are Vector."},
	}}
	injectActNote(body)
	injectActNote(body) // dock status may change: replaced, never doubled
	injectActNote(body)
	sys := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if n := strings.Count(sys, "<body_actions>"); n != 1 {
		t.Fatalf("body_actions blocks = %d, want 1", n)
	}
	if !strings.HasPrefix(sys, "You are Vector.") {
		t.Errorf("base prompt clobbered: %q", sys)
	}
	for _, id := range actTagVocab {
		if !strings.Contains(sys, "[act:"+id+"]") {
			t.Errorf("vocabulary missing %s", id)
		}
	}
}
