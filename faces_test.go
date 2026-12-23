package main

import "testing"

func TestValidFaceName(t *testing.T) {
	ok := []string{"Maya", "Fred", "Nonna Pina", "Dada'"}
	for _, s := range ok {
		if !validFaceName(s) {
			t.Errorf("%q should be valid", s)
		}
	}
	bad := []string{"", " x", "a", "wayfarwayfarwayfarwayfarwayfarwayfarwayfarway",
		`Maya"; drop`, "one\ntwo", "{{getImage}}", "cat|dog", "a`b", "$(x)", "<b>", `q\x`}
	for _, s := range bad {
		if validFaceName(s) {
			t.Errorf("%q should be rejected", s)
		}
	}
}

func TestFaceStartGuards(t *testing.T) {
	old := faces
	faces = &faceTrainer{}
	defer func() { faces = old }()

	if err := faces.Start(""); err == nil {
		t.Error("empty name must be rejected")
	}
	if err := faces.Start("x"); err == nil {
		t.Error("1-char name must be rejected")
	}
	// busy gate
	faces.busy = true
	if err := faces.Start("Maya"); err == nil {
		t.Error("second enrollment while busy must be refused")
	}
	faces.busy = false
	// game gate: the game owns the robot's voice + control
	hs.mu.Lock()
	hs.running = true
	hs.mu.Unlock()
	if err := faces.Start("Maya"); err == nil {
		t.Error("face learning must not start during hide-and-seek")
	}
	hs.mu.Lock()
	hs.running = false
	hs.mu.Unlock()

	snap := faces.Snapshot()
	if snap["busy"] != false {
		t.Error("guards must not flip busy")
	}
	if snap["status"] != "" {
		t.Errorf("guards must not touch status: %v", snap["status"])
	}
}

func TestFaceBusyProactiveParkingLot(t *testing.T) {
	old := faces
	faces = &faceTrainer{busy: true}
	defer func() { faces = old }()
	if !faceBusy() {
		t.Error("faceBusy must report true")
	}
	if err := pro.Fire(); err == nil {
		t.Error("proactive must refuse to fire while a face is being learned")
	}
}
