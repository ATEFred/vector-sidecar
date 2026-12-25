package main

import (
	"strings"
	"testing"
)

func TestActTagsExtract(t *testing.T) {
	clean, steps := actTags("[act:spin] Sure, watch this!")
	if len(steps) != 1 || steps[0].A != "spin" {
		t.Fatalf("bare stunt tag not extracted: %+v", steps)
	}
	if clean != "Sure, watch this!" {
		t.Errorf("speech not cleaned: %q", clean)
	}

	// unknown ids are swallowed silently, known ones still survive
	clean, steps = actTags("Okay [act:fly] [act:dance], dancing!")
	if len(steps) != 1 || steps[0].A != "dance" {
		t.Errorf("unknown id must be ignored, known kept: %+v", steps)
	}
	if strings.Contains(clean, "act:") || strings.Contains(clean, "fly") {
		t.Errorf("tag leaked into speech: %q", clean)
	}

	// case-insensitive, tag-only emission cleans to empty
	clean, steps = actTags("[ACT:turn_around]")
	if len(steps) != 1 || steps[0].A != "turn_around" || clean != "" {
		t.Errorf("tag-only: steps=%+v clean=%q", steps, clean)
	}

	// a stream that died mid-tag must never speak brackets
	if got := trimPartialActTag("You got it [act:"); got != "You got it" {
		t.Errorf("partial tag not trimmed: %q", got)
	}
	if got := trimPartialActTag("[ is a bracket in normal text"); got != "[ is a bracket in normal text" {
		t.Errorf("normal bracket trimmed: %q", got)
	}
}

func TestActTagsParametric(t *testing.T) {
	clean, steps := actTags(`[act:drive l=60 r=110 ms=900][act:lift dir=up ms=800] Bending right, arm up!`)
	if len(steps) != 2 {
		t.Fatalf("two-step sequence lost: %+v", steps)
	}
	if steps[0] != (motorStep{A: "drive", L: 60, R: 110, Ms: 900}) {
		t.Errorf("drive step mangled: %+v", steps[0])
	}
	if steps[1] != (motorStep{A: "lift", S: 1, Ms: 800}) {
		t.Errorf("lift step mangled: %+v", steps[1])
	}
	if clean != "Bending right, arm up!" {
		t.Errorf("speech not cleaned: %q", clean)
	}

	// exact-angle turn -> calibrated wheel command (90 deg ~ GAME_TURN_MS)
	_, steps = actTags("[act:turn deg=-45] A shy quarter turn.")
	if len(steps) != 1 || steps[0].L != -90 || steps[0].R != 90 {
		t.Fatalf("ccw turn not translated: %+v", steps)
	}
	if want := 45 * 1300 / 90; steps[0].Ms != want {
		t.Errorf("turn ms = %d, want %d", steps[0].Ms, want)
	}

	// micro-turns are noise, not motion
	if _, steps = actTags("[act:turn deg=3] Like this?"); len(steps) != 0 {
		t.Errorf("3-degree twitch should be skipped: %+v", steps)
	}

	// head: words AND numbers both parse; unknown params ignored
	_, steps = actTags("[act:head dir=down foo=7 ms=400]")
	if len(steps) != 1 || steps[0].A != "head" || steps[0].S != -1 || steps[0].Ms != 400 {
		t.Errorf("head tag mangled: %+v", steps)
	}

	// parameterized unknown name dies with its params
	if _, steps = actTags("[act:hover height=20 ms=900]"); len(steps) != 0 {
		t.Errorf("hover is not a robot: %+v", steps)
	}
}

func TestActPlanGoesThroughSanitizer(t *testing.T) {
	// runaway values from the model must end up clamped, exactly like the
	// separate motor planner's output: 999 -> +-190 speed, 9999 ms -> 5000
	_, steps := actTags("[act:drive l=999 r=-999 ms=9999]")
	if len(steps) != 1 {
		t.Fatalf("drive tag lost: %+v", steps)
	}
	p := &motorPlan{Actions: steps}
	sanitizePlan(p)
	if len(p.Actions) != 1 {
		t.Fatalf("valid step dropped: %+v", p.Actions)
	}
	if p.Actions[0].L != 190 || p.Actions[0].R != -190 || p.Actions[0].Ms != 5000 {
		t.Errorf("plan not clamped: %+v", p.Actions[0])
	}
}

func TestActNoteInjectSingle(t *testing.T) {
	body := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "You are Vector."},
	}}
	injectActNote(body)
	injectActNote(body) // dock status may change: replaced, never doubled
	injectActNote(body)
	sys := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if n := strings.Count(sys, "<body_actions>"); n != 1 {
		t.Fatalf("body_actions blocks = %d, want 1", n)
	}
	if !strings.HasPrefix(sys, "You are Vector.") {
		t.Errorf("base prompt clobbered: %q", sys)
	}
	for _, tok := range []string{"[act:spin]", "[act:drive l=", "[act:turn deg=", "[act:lift dir=", "[act:head dir=", "[act:wait ms="} {
		if !strings.Contains(sys, tok) {
			t.Errorf("note missing vocabulary %s", tok)
		}
	}
}

// the bare-tag vocabulary and the executor's stunt table must never drift.
func TestActStuntNamesLockstep(t *testing.T) {
	for _, name := range actStuntNames {
		if _, ok := llmStunts[name]; !ok {
			t.Errorf("actStuntNames has %s but llmStunts cannot execute it", name)
		}
	}
	for name := range llmStunts {
		found := false
		for _, n := range actStuntNames {
			if n == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("llmStunts has %s but the note never advertises it", name)
		}
	}
}
