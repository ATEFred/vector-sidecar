// noaudio.go: silence must never reach the free-form model.
//
// When a wake window expires without hearing anything, wire-pod fires
// intent_system_noaudio and sends the LLM a request whose user text is EMPTY.
// The model, handed an empty turn plus whatever the notebook/captions contain,
// confabulates: live, after a story and silence, it blurted "Hiding behind the
// sofa cushions is a classic move! ... can he join behind the pillows" - the
// hide-and-seek caption leaking into an unrelated moment.
//
// Fix: the sidecar recognises empty-transcription requests and answers them
// ITSELF without contacting the model. Normally that answer is pure silence
// (no mic re-arm: the conversation ends, wake word needed again). Only when
// the child was talking moments ago AND we have not nudged recently does it
// speak ONE canned, context-free line - inviting a shy kid back in without
// inventing content. Never during a game: the game owns the robot's voice.
package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

type silenceGate struct {
	mu        sync.Mutex
	lastTalk  time.Time // last time we heard the CHILD actually speak
	lastNudge time.Time
	nextLine  int
}

var silences = &silenceGate{}

var silentNudges = []string{
	"Hmm, I thought I heard a secret word! Say it again?",
	"My audio sensors were still warming up. Tell me again?",
	"Beep boop... still listening. I am here when you are ready.",
}

// noteExchange marks that real speech just went through the proxy.
func (g *silenceGate) noteExchange() {
	g.mu.Lock()
	g.lastTalk = time.Now()
	g.mu.Unlock()
}

// reply picks the canned answer for a silent turn: "" means stay silent.
func (g *silenceGate) reply(now time.Time) string {
	if env("SILENT_NUDGE", "on") != "on" {
		return ""
	}
	if hsBusy() {
		return "" // a game is running: it owns the voice, stay out
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	engage := time.Duration(atoiDefault(env("SILENT_ENGAGE_MIN", "3"), 3)) * time.Minute
	cooldown := time.Duration(atoiDefault(env("SILENT_NUDGE_MIN", "5"), 5)) * time.Minute
	if now.Sub(g.lastTalk) > engage {
		return "" // nobody was talking: wake misfire or empty room
	}
	if now.Sub(g.lastNudge) < cooldown {
		return "" // already invited them back recently; more silence
	}
	g.lastNudge = now
	line := silentNudges[g.nextLine%len(silentNudges)]
	g.nextLine++
	log.Printf("noaudio: engaged silence - nudging (cooldown %v)", cooldown)
	return line
}

// isNonSpeechTranscript: Whisper sometimes transcribes the ROOM instead of
// words - "(door creaks)", "[music]", "♪ ♪" - and one classic silence
// hallucination. Those are silent turns wearing a disguise: sending them to
// the model invites confabulation ("A door! Did someone arrive?").
func isNonSpeechTranscript(s string) bool {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return true
	}
	if strings.HasPrefix(s, "♪") || strings.HasSuffix(s, "♪") {
		return true
	}
	if s == "thanks for watching" || s == "thanks for watching!" {
		return true
	}
	s = strings.Trim(s, ".!?… ")
	if len(s) >= 3 && (s[0] == '(' || s[0] == '[') {
		closer := ')'
		if s[0] == '[' {
			closer = ']'
		}
		if s[len(s)-1] == byte(closer) {
			return true
		}
	}
	return false
}

// isSilentChatReq reports true for chat-completion requests whose latest user
// message is empty/whitespace: the signature of intent_system_noaudio.
// Anything unparseable is NOT silent - it flows on to the normal pipeline.
func isSilentChatReq(raw []byte) bool {
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	if _, ok := body["messages"]; !ok {
		return false
	}
	return isNonSpeechTranscript(extractUserText(body))
}

// serveSilent answers a silent turn without touching the model, matching the
// shape wire-pod expects (SSE or JSON, whichever the request asked for).
// No NVR on pure silence: the conversation closes cleanly instead of looping
// wake-window -> silence -> wake-window.
func serveSilent(w http.ResponseWriter, raw []byte) {
	serveAnswer(w, raw, silences.reply(time.Now()))
}

// servePureSilence closes a turn without speech and without re-arming the
// mic: used when something else (the game) takes over the robot's voice.
func servePureSilence(w http.ResponseWriter, raw []byte) { serveAnswer(w, raw, "") }

// serveLine answers an intercepted turn with ONE spoken sentence and NO
// mic re-arm. Wire-pod's StreamingKGSim treats a zero-content reply as an
// LLM failure and says "There was an error getting data from the L.L.M."
// (proven live on stunt/game starts) - so intercepted turns must always
// carry a real sentence; the stunt's own voice is reserved for its outro.
func serveLine(w http.ResponseWriter, raw []byte, text string) {
	if text == "" {
		text = "Beep. Okay."
	}
	chain.spoke(text)
	writeAnswer(w, raw, text)
}

func serveAnswer(w http.ResponseWriter, raw []byte, text string) {
	if text != "" {
		text += " " + voiceRequestTag // invite a reply, then it's the kid's move
		chain.spoke(text)
	}
	writeAnswer(w, raw, text)
}

func writeAnswer(w http.ResponseWriter, raw []byte, text string) {
	stream := true
	var body map[string]any
	if json.Unmarshal(raw, &body) == nil {
		if s, ok := body["stream"].(bool); ok {
			stream = s
		}
	}
	if !stream {
		resp := map[string]any{
			"object": "chat.completion",
			"model":  "nothink-sidecar",
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": text},
				"finish_reason": "stop",
			}},
		}
		out, _ := json.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", itoa(int64(len(out))))
		_, _ = w.Write(out)
		return
	}
	chunk := func(content string, last bool) string {
		delta := map[string]any{}
		if content != "" {
			delta["content"] = content
		}
		ch := map[string]any{"index": 0, "delta": delta}
		if last {
			ch["finish_reason"] = "stop"
		}
		b, _ := json.Marshal(map[string]any{
			"object":  "chat.completion.chunk",
			"model":   "nothink-sidecar",
			"created": time.Now().Unix(),
			"choices": []any{ch},
		})
		return "data: " + string(b) + "\n\n"
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	if text != "" {
		_, _ = io.WriteString(w, chunk(text, false))
	}
	_, _ = io.WriteString(w, chunk("", true))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
