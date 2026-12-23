package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func chatBody(content string) []byte {
	b, _ := json.Marshal(map[string]any{
		"model":   "m",
		"stream":  true,
		"messages": []any{
			map[string]any{"role": "system", "content": "persona"},
			map[string]any{"role": "user", "content": content},
		},
	})
	return b
}

func TestIsSilentChatReq(t *testing.T) {
	if !isSilentChatReq(chatBody("")) {
		t.Error("empty user text must count as silent (no-audio intent)")
	}
	if !isSilentChatReq(chatBody("   \n ")) {
		t.Error("whitespace-only must count as silent")
	}
	parts, _ := json.Marshal(map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": ""},
			}},
		},
	})
	if !isSilentChatReq(parts) {
		t.Error("empty text-parts must count as silent")
	}
	if isSilentChatReq(chatBody("tell me a story")) {
		t.Error("real question must NOT be treated as silent")
	}
	if isSilentChatReq([]byte("total garbage")) {
		t.Error("unparseable body must flow to the normal pipeline")
	}
	if isSilentChatReq([]byte(`{"model":"m"}`)) {
		t.Error("body without messages is not a chat request")
	}
}

func TestSilenceGate(t *testing.T) {
	g := &silenceGate{}
	now := time.Now()
	if g.reply(now) != "" {
		t.Error("no conversation ever -> must stay silent (wake misfire)")
	}
	g.noteExchange()
	if g.reply(now.Add(time.Minute)) == "" {
		t.Error("child was just talking -> one nudge expected")
	}
	if g.reply(now.Add(90 * time.Second)) != "" {
		t.Error("second silence right after a nudge must be silent")
	}
	// cooldown expired, engagement window long gone -> silent again
	g2 := &silenceGate{lastTalk: now.Add(-30 * time.Minute), lastNudge: now.Add(-30 * time.Minute)}
	if g2.reply(now) != "" {
		t.Error("empty room after cooldown must stay silent")
	}
	// cooldown expired while still engaged -> nudge again
	g3 := &silenceGate{lastTalk: now, lastNudge: now.Add(-6 * time.Minute)}
	if g3.reply(now) == "" {
		t.Error("engaged silence after cooldown should nudge once more")
	}
}

func TestServeSilentPureSilence(t *testing.T) {
	old := silences
	silences = &silenceGate{}
	defer func() { silences = old }()

	rec := httptest.NewRecorder()
	serveSilent(rec, chatBody(""))
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "data: [DONE]") {
		t.Errorf("stream must terminate with [DONE]: %q", body)
	}
	if strings.Contains(body, "newVoiceRequest") {
		t.Error("pure silence must NOT re-arm the mic (would loop wake windows)")
	}
	if strings.Contains(body, `{"content":`) {
		t.Errorf("pure silence must carry no spoken text: %q", body)
	}
}

func TestServeSilentNudge(t *testing.T) {
	old := silences
	silences = &silenceGate{lastTalk: time.Now()}
	defer func() { silences = old }()

	rec := httptest.NewRecorder()
	serveSilent(rec, chatBody(""))
	body := rec.Body.String()
	if !strings.Contains(body, "secret word") {
		t.Errorf("engaged silence should nudge with canned line: %q", body)
	}
	if !strings.Contains(body, "newVoiceRequest") {
		t.Error("nudge should re-arm the mic so the shy kid can answer")
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Error("stream must terminate with [DONE]")
	}
}

func TestServeSilentJSONMode(t *testing.T) {
	old := silences
	silences = &silenceGate{}
	defer func() { silences = old }()

	rec := httptest.NewRecorder()
	serveSilent(rec, []byte(`{"stream":false,"messages":[{"role":"user","content":""}]}`))
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type = %q", ct)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v (%s)", err, rec.Body.String())
	}
	if resp.Choices[0].Message.Content != "" {
		t.Errorf("pure silence JSON must be empty, got %q", resp.Choices[0].Message.Content)
	}
}

func TestNudgeRespectsGame(t *testing.T) {
	old := silences
	silences = &silenceGate{lastTalk: time.Now()}
	defer func() { silences = old }()

	hs.mu.Lock()
	hs.running = true
	hs.mu.Unlock()
	defer func() {
		hs.mu.Lock()
		hs.running = false
		hs.mu.Unlock()
	}()

	if got := silences.reply(time.Now()); got != "" {
		t.Error("during a game the game owns the voice: nudge must be suppressed")
	}
}
