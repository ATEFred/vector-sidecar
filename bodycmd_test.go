package main

import (
	"strings"
	"testing"
)

func TestLooksPhysical(t *testing.T) {
	orders := []string{
		"move forwards as fast as you can",
		"can you go left",
		"hey vector drive in a circle",
		"roll backwards",
		"come here",
		"look up",
		"back up a bit",
		"muoviti velocemente a destra",
		"vai avanti",
		"gira su te stesso",
		"please spin",
		"run as fast as possible",
		"go ahead and spin in a circle",
		"race as fast as you can. move forwards.",
		"vroom vroom",
		"find botley",
		"search for your ball",
		"cerca il dinosauro",
	}
	chatter := []string{
		"how fast can you go",
		"how old are you",
		"i want to go to school tomorrow",
		"look at my drawing",
		"look at this!",
		"go to sleep",
		"go on, tell me",
		"go ahead, I am listening",
		"come on vector",
		"do you move a lot",
		"tell me a story",
		"what happens if you spin",
		"and then what happens",
		"my dog runs fast",
		"find out what stars are made of", // research request, not a drive
		"cerca di stare zitto",            // "try to be quiet": idiom, not a search
	}
	for _, s := range orders {
		if !looksPhysical(commandText(strings.ToLower(s))) {
			t.Errorf("should look physical: %q", s)
		}
	}
	for _, s := range chatter {
		if looksPhysical(commandText(strings.ToLower(s))) {
			t.Errorf("should be chatter: %q", s)
		}
	}
}

func TestSanitizeMotorPlan(t *testing.T) {
	p := &motorPlan{
		Say: "",
		Actions: []motorStep{
			{"drive", 999, -999, 0, 9000},
			{"teleport", 0, 0, 0, 500},
			{"race", 999, 999, 5, 9999}, // bare stunt: fields zeroed, kept
			{"lift", 0, 0, 7, 9000},
			{"wait", 0, 0, 0, 40},
		},
	}
	sanitizePlan(p)
	if strings.TrimSpace(p.Say) == "" {
		t.Error("empty Say must get a fallback")
	}
	if len(p.Actions) != 4 {
		t.Fatalf("unknown action must be dropped, stunt kept, got %+v", p.Actions)
	}
	if p.Actions[0].L != 190 || p.Actions[0].R != -190 || p.Actions[0].Ms != 5000 {
		t.Errorf("drive not clamped: %+v", p.Actions[0])
	}
	if p.Actions[1].A != "race" || p.Actions[1].Ms != 0 || p.Actions[1].L != 0 {
		t.Errorf("stunt step mangled: %+v", p.Actions[1])
	}
	if p.Actions[2].S != 1 || p.Actions[2].Ms != 2500 {
		t.Errorf("lift not clamped: %+v", p.Actions[2])
	}
	// time budget: lifts at max 2500 each - total must stop at 20000 ms.
	wall := &motorPlan{Say: "go", Actions: make([]motorStep, 0)}
	for i := 0; i < 12; i++ {
		wall.Actions = append(wall.Actions, motorStep{A: "lift", S: 1, Ms: 2500})
	}
	sanitizePlan(wall)
	total := 0
	for _, s := range wall.Actions {
		total += s.Ms
	}
	if len(wall.Actions) != 8 || total != 20000 {
		t.Errorf("time budget not enforced: %d steps, %d ms", len(wall.Actions), total)
	}
}

func TestRegistryWheelsFlags(t *testing.T) {
	// Every stunt that moves wheels must be flagged, or the on-dock guard
	// silently lets it promise motion the firmware will swallow.
	want := map[string]bool{
		"explore": true, "dance": true, "spin": true,
		"come_here": true, "shake_head": true,
		"arms": false, "high_five": false, "look_up": false,
		"look_down": false, "nod": false,
	}
	for i := range bodyActions {
		a := &bodyActions[i]
		if w, ok := want[a.ID]; ok && a.needsWheels != w {
			t.Errorf("%s: needsWheels=%v, want %v", a.ID, a.needsWheels, w)
		}
	}
	// llm plans with a drive step inherit the flag.
	p := &motorPlan{Say: "x", Actions: []motorStep{{A: "lift", S: 1, Ms: 500}, {A: "drive", L: 50, R: 50, Ms: 500}}}
	if !motorAction(p).needsWheels {
		t.Error("drive step must set needsWheels")
	}
	p2 := &motorPlan{Say: "x", Actions: []motorStep{{A: "head", S: 1, Ms: 500}}}
	if motorAction(p2).needsWheels {
		t.Error("head-only plan must not need wheels")
	}
}

func TestMotorDecisionFlow(t *testing.T) {
	// Stub all robot-facing seams.
	oldPlan, oldSay, oldStart, oldDock, oldActive := planMotor, motorRobotSay, startActionFn, dockedNow, motorESN
	defer func() {
		planMotor, motorRobotSay, startActionFn, dockedNow, motorESN = oldPlan, oldSay, oldStart, oldDock, oldActive
	}()
	motorESN = func() (string, error) { return "test-esn", nil }
	var said []string
	motorRobotSay = func(esn, text string) { said = append(said, text) }
	var started *motorPlan
	startActionFn = func(a *bodyAction, intro string, speak bool) error {
		return nil
	}
	dockedNow = func() bool { return false }

	// planner error -> admit it out loud
	planMotor = func(string) (*motorPlan, error) { return nil, errBadUpstream }
	decideMotorOrder("wiggle something", "x") // placeholder already "spoken"
	if len(said) != 1 || !strings.Contains(said[0], "planner jammed") {
		t.Errorf("want jam admission, got %v", said)
	}

	// impossible -> decline line, no action
	said = nil
	planMotor = func(string) (*motorPlan, error) {
		return &motorPlan{Say: "No legs! I am a wheeled bot."}, nil
	}
	decideMotorOrder("backflip", "x")
	if len(said) != 1 || !strings.Contains(said[0], "No legs") {
		t.Errorf("want decline, got %v", said)
	}

	// drive while docked -> honest dock line
	said = nil
	dockedNow = func() bool { return true }
	planMotor = func(string) (*motorPlan, error) {
		return &motorPlan{Say: "Zoomies!", Actions: []motorStep{{A: "drive", L: 100, R: 100, Ms: 1000}}}, nil
	}
	decideMotorOrder("go fast", "x")
	if len(said) != 1 || !strings.Contains(said[0], "dock") {
		t.Errorf("want dock refusal, got %v", said)
	}

	// drive off dock -> action started
	dockedNow = func() bool { return false }
	startActionFn = func(a *bodyAction, intro string, speak bool) error {
		started = &motorPlan{}
		return nil
	}
	decideMotorOrder("go fast", "x")
	if started == nil {
		t.Error("expected action start off dock")
	}
}

func TestParseMotorPlan(t *testing.T) {
	for _, in := range []string{
		`{"say":"Beep!","done":"","actions":[{"a":"drive","l":60,"r":60,"ms":800}]}`,
		"```json\n{\"say\":\"Beep!\",\"actions\":[]}\n```",
		`Sure! {"say":"Beep!","actions":[{"a":"wait","ms":100}]}`,
	} {
		p, err := parseMotorPlan(in)
		if err != nil || p.Say != "Beep!" {
			t.Errorf("parse failed for %q: %+v %v", in, p, err)
		}
	}
	for _, junk := range []string{"", "no json here", "{broken"} {
		if _, err := parseMotorPlan(junk); err == nil {
			t.Errorf("junk must fail: %q", junk)
		}
	}
}
