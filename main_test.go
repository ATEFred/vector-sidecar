package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// --- helpers replicating wire-pod's consumer exactly ---

var knownCmds = map[string]bool{
	"playAnimation": true, "playAnimationWI": true,
	"getImage": true, "newVoiceRequest": true, "playSound": true,
}

// speakable returns the concatenated text wire-pod would send to SayText
// for one respSlice sentence (GetActionsFromString, SayText actions only).
func speakable(input string) string {
	var out []string
	addText := func(text string) {
		text = strings.TrimSpace(strings.ReplaceAll(text, "}}", ""))
		if text != "" {
			out = append(out, text)
		}
	}
	rest := input
	for {
		open := strings.Index(rest, "{{")
		if open == -1 {
			addText(rest)
			break
		}
		addText(rest[:open])
		rest = rest[open+2:]
		end := strings.Index(rest, "}}")
		if end == -1 {
			addText(rest)
			break
		}
		cmd, _, _ := strings.Cut(rest[:end], "||")
		rest = rest[end+2:]
		_ = knownCmds[strings.TrimSpace(cmd)]
	}
	return strings.Join(out, " ")
}

func TestRepairTags(t *testing.T) {
	cases := []struct{ in, want string }{
		// the exact observed corruption: quote, missing {{
		{`"playAnimationWI||thinking}} Hmm that is a tough choice.`,
			`"{{playAnimationWI||thinking}} Hmm that is a tough choice.`},
		// canonical form untouched
		{`{{playAnimationWI||happy}} Here comes a high five!`,
			`{{playAnimationWI||happy}} Here comes a high five!`},
		// mid-sentence untouched
		{`Sure thing! {{playAnimationWI||happy}} do homework first.`,
			`Sure thing! {{playAnimationWI||happy}} do homework first.`},
		// single closing brace gets completed
		{`{playAnimation||celebrate} Yay`, `{{playAnimation||celebrate}} Yay`},
		// broken with no leading char at all
		{`playSound||meow}} Listen`, `{{playSound||meow}} Listen`},
		// ordinary prose untouched
		{`Blue light scatters more.`, `Blue light scatters more.`},
	}
	for _, c := range cases {
		if got := repairTags(c.in); got != c.want {
			t.Errorf("repairTags(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

func TestLastSentenceEnd(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{`Hello world.`, len("Hello world.")},
		{`Hello wor`, 0},
		{`{{playAnimationWI||happy}} Hi there. More`, len("{{playAnimationWI||happy}} Hi there.")},
		{`{{cmd||wait.}} hold`, 0}, // terminator inside a tag must not split
	}
	for _, c := range cases {
		if got := lastSentenceEnd(c.in); got != c.want {
			t.Errorf("lastSentenceEnd(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// fake upstream: deltas the way gufo emits them, including the homework
// response corruption, split at nasty points (tags cut across deltas).
func TestEndToEndStream(t *testing.T) {
	events := []string{
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"\"playAnim"}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"ationWI||thinking}} Hmm tha"}}]}`,
		`: keepalive`,
		``,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"t is a tough choice."}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":" {{playAnimationWI||happy}} But early finish "}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"means more TV!"}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`[DONE]`,
	}
	var upstream strings.Builder
	for _, e := range events {
		switch {
		case e == ``:
			upstream.WriteString("\n")
		case strings.HasPrefix(e, ":"):
			upstream.WriteString(e + "\n")
		default:
			upstream.WriteString("data: " + e + "\n\n")
		}
	}

	r := fixSSEBody(io.NopCloser(strings.NewReader(upstream.String())), nil)
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}

	// Reassemble the way wire-pod does: accumulate all Delta.Content.
	var content strings.Builder
	gotDone := false
	for _, line := range strings.Split(string(got), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		p := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if p == "[DONE]" {
			gotDone = true
			continue
		}
		var ev sseChunk
		if json.Unmarshal([]byte(p), &ev) != nil {
			t.Fatalf("filter emitted non-JSON data line: %q", p)
		}
		if len(ev.Choices) > 0 && ev.Choices[0].Delta != nil {
			content.WriteString(ev.Choices[0].Delta.Content)
		}
	}
	if !gotDone {
		t.Error("[DONE] was not passed through")
	}

	want := `"{{playAnimationWI||thinking}} Hmm that is a tough choice. {{playAnimationWI||happy}} But early finish means more TV!`
	if content.String() != want {
		t.Errorf("reassembled content:\n got %q\nwant %q", content.String(), want)
	}

	// The acid test: what would be SPOKEN, per wire-pod sentence.
	for _, sentence := range splitSentences(content.String()) {
		spoken := speakable(sentence)
		if strings.Contains(spoken, "||") || strings.Contains(spoken, "}}") || strings.Contains(spoken, "{{") {
			t.Errorf("would still speak a tag! sentence=%q spoken=%q", sentence, spoken)
		}
	}
}

func TestForceConversationNote(t *testing.T) {
	fullPrompt := "You are a helpful robot.\n\n" + noteNotInConv
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": fullPrompt},
			map[string]any{"role": "user", "content": "how are you"},
			map[string]any{"role": "system", "content": []any{
				map[string]any{"type": "text", "text": "part one " + noteNotInConv},
			}},
		},
	}
	if !forceConversationNote(body) {
		t.Fatal("expected a rewrite")
	}
	sys := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(sys, "NOT in 'conversation' mode") {
		t.Errorf("old note still present: %q", sys)
	}
	if !strings.Contains(sys, noteForcedConv) || !strings.Contains(sys, "{{newVoiceRequest||now}}") {
		t.Errorf("forced note missing: %q", sys)
	}
	if strings.Contains(sys, "You are a helpful robot.") == false {
		t.Error("surrounding prompt must survive")
	}
	part := body["messages"].([]any)[2].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(part, noteForcedConv) {
		t.Errorf("multimodal part not rewritten: %q", part)
	}
	// a body already in (soft) KG conversation mode gets upgraded
	kg := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "whatever\n\n" + noteKGConv},
	}}
	if !forceConversationNote(kg) {
		t.Error("KG conversation note should be upgraded")
	}
	kgSys := kg["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(kgSys, noteForcedConv) {
		t.Errorf("KG note not upgraded: %q", kgSys)
	}
	// idempotent: already-forced body untouched
	before := kgSys
	forceConversationNote(kg)
	if kg["messages"].([]any)[0].(map[string]any)["content"].(string) != before {
		t.Error("forced note must be stable (no double-rewrite)")
	}
}

func TestForcedVoiceRequestInjection(t *testing.T) {
	forceConv = true
	defer func() { forceConv = false }()

	run := func(t *testing.T, deltas ...string) string {
		t.Helper()
		var up strings.Builder
		for _, d := range deltas {
			b, _ := json.Marshal(map[string]any{
				"id": "c", "object": "chat.completion.chunk", "created": 1, "model": "m",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": d}}},
			})
			up.WriteString("data: " + string(b) + "\n\n")
		}
		up.WriteString("data: [DONE]\n\n")
		got, err := io.ReadAll(fixSSEBody(io.NopCloser(strings.NewReader(up.String())), nil))
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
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
				t.Fatalf("non-JSON output line: %q", p)
			}
			if len(ev.Choices) > 0 && ev.Choices[0].Delta != nil {
				out.WriteString(ev.Choices[0].Delta.Content)
			}
		}
		return out.String()
	}

	// model forgot the command -> appended
	got := run(t, "It is mostly round. ", "It looks different as it moves.")
	if !strings.HasSuffix(got, voiceRequestTag) {
		t.Errorf("expected re-arm appended, got %q", got)
	}

	// model used it -> exactly one
	got = run(t, "Hi there! Do you like moons? ", "{{newVoiceRequest||now}}")
	if n := strings.Count(got, "newVoiceRequest"); n != 1 {
		t.Errorf("expected exactly one newVoiceRequest, got %d in %q", n, got)
	}

	// token split across deltas must still count as present
	got = run(t, "Hello. {{newVoice", "Request||now}}")
	if n := strings.Count(got, "newVoiceRequest"); n != 1 {
		t.Errorf("split token mishandled: %d occurrences in %q", n, got)
	}

	// goodbye -> no re-arm, conversation ends
	got = run(t, "Goodbye! See you tomorrow, human.")
	if strings.Contains(got, "newVoiceRequest") {
		t.Errorf("goodbye must not re-arm the mic: %q", got)
	}
}

// splitSentences mimics wire-pod's kgsim loop over the final content.
func splitSentences(s string) []string {
	var out []string
	for s != "" {
		i, sep := findEnd(s)
		if i == -1 {
			out = append(out, strings.TrimSpace(s))
			break
		}
		out = append(out, strings.TrimSpace(s[:i+len(sep)]))
		s = s[i+len(sep):]
	}
	return out
}

func findEnd(text string) (int, string) {
	seps := []string{"...", ".\"", `."`, ".", "?", "!"}
	depth := 0
	for i := 0; i < len(text); i++ {
		if strings.HasPrefix(text[i:], "{{") {
			depth++
			i++
			continue
		}
		if strings.HasPrefix(text[i:], "}}") {
			if depth > 0 {
				depth--
			}
			i++
			continue
		}
		if depth > 0 {
			continue
		}
		for _, sep := range seps {
			if strings.HasPrefix(text[i:], sep) {
				return i, sep
			}
		}
	}
	return -1, ""
}
