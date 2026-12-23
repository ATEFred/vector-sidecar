package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGameVoiceRegex(t *testing.T) {
	starts := []string{
		"let's play hide and seek",
		"play hide and seek",
		"hide and seek",
		"can we play hide-and-seek",
		"i want to play hide and seek",
		"hey vector let's play hide and seek",
		"giochiamo a nascondino",
	}
	for _, s := range starts {
		if !reGameVoiceStart.MatchString(strings.ToLower(s)) {
			t.Errorf("should start the game: %q", s)
		}
	}
	notStarts := []string{
		"what is your name", "tell me a story", "where is the sofa",
		"I am hiding", "seek help", "hide my toys",
	}
	for _, s := range notStarts {
		if reGameVoiceStart.MatchString(strings.ToLower(s)) {
			t.Errorf("must NOT start the game: %q", s)
		}
	}
	stops := []string{"stop playing", "stop the game", "game over", "stop it", "gioco finito"}
	for _, s := range stops {
		if !reGameVoiceStop.MatchString(strings.ToLower(s)) {
			t.Errorf("should stop the game: %q", s)
		}
	}
}

func TestServePureSilence(t *testing.T) {
	rec := httptest.NewRecorder()
	servePureSilence(rec, chatBody("let's play hide and seek"))
	body := rec.Body.String()
	if !strings.Contains(body, "data: [DONE]") {
		t.Errorf("must terminate cleanly: %q", body)
	}
	if strings.Contains(body, "content") {
		t.Errorf("game intercept must speak nothing (the game announces itself): %q", body)
	}
}
