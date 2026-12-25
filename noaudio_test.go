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
		"model":  "m",
		"stream": true,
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
	if got, reArm := g.reply(now); got == "" || reArm {
		t.Errorf("wake misfire: one sentence, NO re-arm (loop risk); got %q/%v", got, reArm)
	}
	g.noteExchange()
	if got, reArm := g.reply(now.Add(time.Minute)); !strings.Contains(got, "again") && !strings.Contains(got, "listening") {
		t.Errorf("child was just talking -> nudge expected, got %q", got)
	} else if !reArm {
		t.Error("nudge must re-arm the mic so the shy kid can answer")
	}
	if got, reArm := g.reply(now.Add(90 * time.Second)); got == "" || strings.Contains(got, "again") || reArm {
		t.Errorf("second silence during cooldown -> short present line, no re-arm; got %q/%v", got, reArm)
	}
	g3 := &silenceGate{lastTalk: now, lastNudge: now.Add(-6 * time.Minute)}
	if got := func() string { l, _ := g3.reply(now); return l }(); !strings.Contains(got, "again") && !strings.Contains(got, "listening") {
		t.Errorf("engaged silence after cooldown should nudge once more, got %q", got)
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
	if !strings.Contains(body, "Hmm?") && !strings.Contains(body, "I am here") && !strings.Contains(body, "right here") {
		t.Errorf("misfire must get one short present line, got %q", body)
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
	if resp.Choices[0].Message.Content == "" {
		t.Error("empty content makes the firmware announce an LLM error; must carry one sentence")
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

	if got, reArm := silences.reply(time.Now()); !strings.Contains(got, "game") || reArm {
		t.Errorf("during a game a game-aware line (no re-arm) must satisfy the firmware, got %q/%v", got, reArm)
	}
}
