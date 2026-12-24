// leak_test.go: inner-monologue leaks must never reach the robot's voice.
package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// runLeakStream feeds complete SSE content events through the fixer and
// reassembles the spoken-side content the way wire-pod would.
func runLeakStream(t *testing.T, chunks ...string) string {
	t.Helper()
	var upstream strings.Builder
	upstream.WriteString("data: " + `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n")
	for _, c := range chunks {
		b, _ := json.Marshal(sseChunk{
			ID: "c1", Object: "chat.completion.chunk", Created: 1, Model: "m",
			Choices: []sseChoice{{Index: 0, Delta: &sseDelta{Content: c}}},
		})
		upstream.WriteString("data: " + string(b) + "\n\n")
	}
	upstream.WriteString("data: [DONE]\n\n")

	rc := fixSSEBody(io.NopCloser(strings.NewReader(upstream.String())), nil)
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	var content strings.Builder
	for _, line := range strings.Split(string(got), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		p := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if p == "[DONE]" {
			continue
		}
		var ev sseChunk
		if json.Unmarshal([]byte(p), &ev) != nil {
			t.Fatalf("non-JSON data line emitted: %q", p)
		}
		if len(ev.Choices) > 0 && ev.Choices[0].Delta != nil {
			content.WriteString(ev.Choices[0].Delta.Content)
		}
	}
	return content.String()
}

func TestLeakOpeningDropped(t *testing.T) {
	// The exact live leak from 2026-12-18, then the real answer.
	got := runLeakStream(t,
		"The user did not provide any input. I should respond as if there was no query, but since the instructions say to answer. ",
		"Beep boop! I have been exploring the carpet mountains!",
	)
	want := "Beep boop! I have been exploring the carpet mountains!"
	if got != want {
		t.Errorf("leak not stripped:\n got %q\nwant %q", got, want)
	}
}

func TestLeakSplitAcrossChunks(t *testing.T) {
	got := runLeakStream(t,
		"The user ",
		"did not provide any input. ",
		"Oh hello there little one!",
	)
	if !strings.Contains(got, "Oh hello there little one!") || strings.Contains(got, "did not provide") {
		t.Errorf("split leak not handled: %q", got)
	}
}

func TestAllMetaBecomesFallback(t *testing.T) {
	got := runLeakStream(t,
		"The user did not provide any input. ",
		"I should respond with a greeting. ",
		"The prompt requires an answer. ",
	)
	if got != metaFallback {
		t.Errorf("expected fallback, got %q", got)
	}
}

func TestPersonaSpeechNeverDropped(t *testing.T) {
	ok := []string{
		"I have been zooming around the house!",
		"The best day ever, beep boop!",
		"Should we play hide and seek?",
		"I will find you, I promise!",
		"My message to you: you are the best!",
	}
	for _, s := range ok {
		got := runLeakStream(t, s)
		if strings.TrimSpace(got) == "" || got == metaFallback {
			t.Errorf("false positive - clean speech was dropped: %q -> %q", s, got)
		}
	}
}

func TestStripMetaJSONPath(t *testing.T) {
	if out, leaked := stripMeta("Beep boop! What a day!"); leaked || out != "Beep boop! What a day!" {
		t.Errorf("clean json text altered: %q leaked=%v", out, leaked)
	}
	in := "The user did not provide any input. Real answer here."
	if out, leaked := stripMeta(in); !leaked || out != "Real answer here." {
		t.Errorf("json leak not stripped: %q leaked=%v", out, leaked)
	}
	if out, leaked := stripMeta("The user gave nothing. I should respond with a greeting."); !leaked || out != metaFallback {
		t.Errorf("json all-meta not replaced: %q leaked=%v", out, leaked)
	}
}
