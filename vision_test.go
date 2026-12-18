// vision_test.go: "what do you see" must be answered from the silent
// caption - the theatrical {{getImage}} countdown never reaches the robot.
package main

import (
	"io"
	"strings"
	"testing"
	"time"
)

func TestLookIntentDetects(t *testing.T) {
	yes := []string{
		"what do you see", "what can you see vector", "what are you looking at",
		"look at this", "do you see this", "what am I holding",
		"what am i building", "describe what you see", "what's in front of you",
		"see this?",
	}
	for _, s := range yes {
		if !reLookIntent.MatchString(strings.ToLower(s)) {
			t.Errorf("look intent MISSED: %q", s)
		}
	}
	no := []string{
		"tell me a story about dinosaurs", "take a picture of me",
		"what's the weather", "I see a dog in my book", "do you like pizza",
		"play hide and seek",
	}
	for _, s := range no {
		if reLookIntent.MatchString(strings.ToLower(s)) {
			t.Errorf("look intent FALSE positive: %q", s)
		}
	}
}

func TestGetImageStrippedForLookQuestion(t *testing.T) {
	forceConv = true
	defer func() { forceConv = false }()
	withTestMem(t)

	up := sseStream("Hold still! {{getImage||the floor in front of me}} I see a red toy car right in front of my treads!")
	got, err := io.ReadAll(fixSSEBody(io.NopCloser(strings.NewReader(up)),
		&reqMeta{UserText: "what do you see", NoGetImage: true}))
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if strings.Contains(s, "getImage") {
		t.Errorf("getImage must be stripped, got: %s", s)
	}
	if !strings.Contains(s, "red toy car") {
		t.Errorf("description lost: %s", s)
	}
	if !strings.Contains(s, "newVoiceRequest") {
		t.Errorf("re-arm lost after strip: %s", s)
	}
}

func TestGetImageUntouchedWithoutFlag(t *testing.T) {
	withTestMem(t)
	up := sseStream("Let me take a new photo! {{getImage||the room}}")
	got, err := io.ReadAll(fixSSEBody(io.NopCloser(strings.NewReader(up)),
		&reqMeta{UserText: "take a picture of me"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "getImage") {
		t.Errorf("photo requests must keep the command, got: %s", got)
	}
}

func TestBareGetImageGetsShyLine(t *testing.T) {
	withTestMem(t)
	up := sseStream("{{getImage||the floor}}")
	got, err := io.ReadAll(fixSSEBody(io.NopCloser(strings.NewReader(up)),
		&reqMeta{UserText: "what do you see", NoGetImage: true}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), imageShyLine) {
		t.Errorf("bare stripped command should speak the shy line, got: %s", got)
	}
	if strings.Contains(string(got), "getImage") {
		t.Errorf("command leaked: %s", got)
	}
}

func TestParseHideSight(t *testing.T) {
	// the live failure: an adult should NEVER count as a found child
	s := parseHideSight(`{"sees":"a grown-up man holding a controller","child":false,"adult":true,"side":"center"}`)
	if s.Child || !s.Adult {
		t.Errorf("adult misclassified: %+v", s)
	}
	s = parseHideSight(`{"sees":"a small girl behind the sofa","child":true,"adult":false,"side":"left"}`)
	if !s.Child || s.Side != "left" {
		t.Errorf("child misclassified: %+v", s)
	}
	s = parseHideSight(`prose noise {"sees":"empty room","child":false,"adult":false,"side":"center"} more prose`)
	if s.Child || s.Sees != "empty room" {
		t.Errorf("embedded JSON not parsed: %+v", s)
	}
	if s = parseHideSight("total garbage"); s.Child {
		t.Error("garbage must yield zero-sight")
	}
}

func TestVisionBlockCountersGetImage(t *testing.T) {
	old := vis
	defer func() { vis = old }()
	vis = &vision{client: proClient}
	vis.mu.Lock()
	vis.last = scene{At: time.Now(), Summary: "A child is building a block tower."}
	vis.mu.Unlock()
	blk := vis.Block()
	if !strings.Contains(blk, "do NOT use the getImage command") {
		t.Errorf("block missing getImage counter-instruction: %s", blk)
	}
	if !strings.Contains(blk, "block tower") {
		t.Errorf("block missing caption: %s", blk)
	}
}
