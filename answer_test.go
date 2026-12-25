package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// The firmware calls any zero-content answer an LLM failure and speaks an
// error line - so every intercepted reply must carry a real sentence, and
// stunt-ish replies must NOT re-arm the mic mid-stunt.
func TestServeLineSentencesNoReArm(t *testing.T) {
	raw := []byte(`{"stream":false,"messages":[]}`)

	rec := httptest.NewRecorder()
	serveLine(rec, raw, "Exploration mode! Stay close.")
	if s := rec.Body.String(); strings.Contains(s, "newVoiceRequest") {
		t.Errorf("serveLine must not re-arm: %s", s)
	} else if !strings.Contains(s, "Exploration mode!") {
		t.Errorf("serveLine lost the sentence: %s", s)
	}

	rec = httptest.NewRecorder()
	serveLine(rec, raw, "") // never empty: firmware would call it an error
	if s := rec.Body.String(); strings.Contains(s, "Beep. Okay.") == false {
		t.Errorf("empty serveLine must fall back to a filler sentence: %s", s)
	}

	rec = httptest.NewRecorder()
	servePureSilence(rec, raw)
	if !strings.Contains(rec.Body.String(), "chat.completion") {
		t.Error("pure silence must still be a well-formed completion")
	}
}
