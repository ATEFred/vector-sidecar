package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// sseDelta builds a minimal upstream SSE body carrying one content delta.
func sseStream(content string) string {
	chunk := map[string]any{
		"id":      "1",
		"object":  "chat.completion.chunk",
		"created": 0,
		"model":   "m",
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{"content": content},
		}},
	}
	b, _ := json.Marshal(chunk)
	return "data: " + string(b) + "\n\ndata: [DONE]\n\n"
}

func TestUserStopPhrases(t *testing.T) {
	match := []string{"bye bye", "bye-bye", "goodbye vector", "be quiet now",
		"shhh", "that's all", "good night", "see you later", "i'm done"}
	for _, s := range match {
		if !isCloseIntent(s) {
			t.Errorf("should be close intent: %q", s)
		}
	}
	noMatch := []string{"tell me about quiet animals", "what is a goodbye",
		"what does goodbye mean", "how do i say goodbye", "the whale sang loudly",
		"more stories", "say hi to mom", "why is the sky blue"}
	for _, s := range noMatch {
		if isCloseIntent(s) {
			t.Errorf("false close intent: %q", s)
		}
	}
}

// When the child closed the conversation, a streamed reply must NOT contain a
// newVoiceRequest re-arm - even if the model emitted one itself.
func TestCloseSuppressesReArmStream(t *testing.T) {
	forceConv = true
	defer func() { forceConv = false }()
	withTestMem(t)

	up := sseStream("Bye bye! Have a good night! " + voiceRequestTag)
	got, err := io.ReadAll(fixSSEBody(io.NopCloser(strings.NewReader(up)), &reqMeta{UserText: "bye bye", Close: true}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "newVoiceRequest") {
		t.Errorf("close must strip re-arm, got: %s", got)
	}
}

// Normal conversation still re-arms.
func TestNormalStillReArmsStream(t *testing.T) {
	forceConv = true
	defer func() { forceConv = false }()
	withTestMem(t)

	up := sseStream("The sky is blue because of light.")
	got, err := io.ReadAll(fixSSEBody(io.NopCloser(strings.NewReader(up)), &reqMeta{UserText: "why is the sky blue"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "newVoiceRequest") {
		t.Errorf("normal chat must re-arm, got: %s", got)
	}
}

func TestCloseSuppressesReArmJSON(t *testing.T) {
	forceConv = true
	defer func() { forceConv = false }()
	withTestMem(t)

	body := map[string]any{"choices": []any{map[string]any{
		"message": map[string]any{"content": "Bye! " + voiceRequestTag},
	}}}
	bb, _ := json.Marshal(body)
	resp := &http.Response{Body: io.NopCloser(bytes.NewReader(bb)), Header: http.Header{}}
	resp.Header.Set("Content-Type", "application/json")
	fixJSONBody(resp, &reqMeta{UserText: "be quiet", Close: true})
	out, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(out), "newVoiceRequest") {
		t.Errorf("close must strip re-arm in JSON, got: %s", out)
	}
}
