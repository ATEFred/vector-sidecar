package main

// acttag: the BODY LEASH for the conversational model himself.
//
// Regex stunt matching is the FAST path, but a six-year-old does not
// phrase commands for a regex ("well, turn around then and look in a
// different view"). The chat model understands every phrasing - so we
// give him action tags at the start of his reply; the sidecar strips
// them at the emit choke point (never spoken) and executes them on the
// shared motor runner: same clamps, dock guard, busy-refusal, aborts.
//
// Two flavours:
//   [act:spin]                          canned stunt (the console registry)
//   [act:drive l=60 r=110 ms=900]       free-form primitives, compose freely
//   [act:turn deg=45]                   exact-angle pivot (calibrated)
//   [act:lift dir=up ms=800]            arm, arbitrary duration
//   [act:head dir=down ms=600]          head pitch
//   [act:wait ms=400]                   pause between moves
//
// The LLM is the brain: stunts are conveniences, not a straitjacket.
// Everything the tags can command goes through sanitizePlan - the same
// trust-nothing gate the separate motor planner passes through.
//
// 2026-12-25 ("Botley incident"): Maya's every sentence missed the
// anchored motion regex and Vector cheerfully lied about turning. Tags
// closed that gap; v18.4 closed the "he can only do seven tricks" gap.

import (
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	reActTag   = regexp.MustCompile(`(?i)\[\s*act:([a-z_]+)((?:[ \t]+[a-z]+=[-+0-9a-z]+)*)\s*\]`)
	reActKV    = regexp.MustCompile(`([a-z]+)=([-+0-9a-z]+)`)
	reActBlock = regexp.MustCompile(`(?s)\n*<body_actions>.*?</body_actions>`)
)

// actStuntNames: bare-tag vocabulary = the stunt registry; llmStunts is
// the executor's copy of the same functions (a test keeps them lockstep).
var actStuntNames = []string{
	"arms", "dance", "spin", "turn_around", "circle", "race",
	"come_here", "explore", "high_five", "look_up", "look_down", "nod", "shake_head",
}

// actFallbackLine covers a tag-only answer: firmware turns empty speech
// into error noise, so the move always travels with a sentence.
const actFallbackLine = "You got it! *beep bop*"

// actUnknownLine: model invented a move that does not exist AND wrote no
// prose - honest in-character cover instead of silence or a lie.
const actUnknownLine = "Beep? My body does not know that trick."

func actNote() string {
	status := "off the dock, wheels free"
	if dockedNow() {
		status = "PARKED ON YOUR DOCK - wheels cannot move, never promise to drive, ask her to pick you up"
	}
	return "\n\n<body_actions>You have a real body: two independently-driven wheels (~110 mm/s brisk walk, max 190), a lift arm, a head that pitches. When she asks you to PHYSICALLY do something - or says \"do it!\" about something you promised - start your reply with action tags, then say in words what you are doing, same language as her. Tags are invisible and must never be mentioned or repeated in words. Canned: [act:dance] [act:race] [act:circle] [act:spin] [act:turn_around] [act:come_here] [act:explore] [act:high_five] [act:arms] [act:nod] [act:shake_head] [act:look_up] [act:look_down]. Free-form - compose any move she imagines: [act:drive l=SPEED r=SPEED ms=TIME] wheels -190..190 mm/s, equal=straight, negative=reverse, opposite=spin in place, l!=r=bends into an arc; [act:turn deg=ANGLE] pivot an exact angle, + is clockwise (45 = a polite quarter turn); [act:lift dir=up ms=1000] arm (dir=down lowers); [act:head dir=up ms=600]; [act:wait ms=400]. Stack several tags for a sequence: \"wiggle back and forth\" = [act:drive l=70 r=70 ms=500][act:drive l=-70 r=-70 ms=500]. Impossible (jump, grab, fly, walk on legs): no tags, decline with wit. Current body status: " + status + ".</body_actions>"
}

// injectActNote refreshes the <body_actions> block on every request:
// stale dock status would make the model promise a drive that cannot
// happen, so old blocks are REPLACED, not skipped (unlike memory notes).
func injectActNote(body map[string]any) {
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok || msg["role"] != "system" {
			continue
		}
		if s, ok := msg["content"].(string); ok {
			msg["content"] = reActBlock.ReplaceAllString(s, "") + actNote()
			return
		}
	}
}

type actTag struct {
	name string
	kv   map[string]int
}

var actDirWords = map[string]int{
	"up": 1, "down": -1, "stop": 0,
	"right": 1, "left": -1, "cw": 1, "ccw": -1,
}

func parseActTag(name, kv string) actTag {
	t := actTag{name: strings.ToLower(name), kv: map[string]int{}}
	for _, m := range reActKV.FindAllStringSubmatch(strings.ToLower(kv), -1) {
		if v, err := strconv.Atoi(m[2]); err == nil {
			t.kv[m[1]] = v
			continue
		}
		if d, ok := actDirWords[m[2]]; ok {
			t.kv[m[1]] = d
		}
	}
	return t
}

func kvMs(kv map[string]int, def int) int {
	if v, ok := kv["ms"]; ok && v != 0 {
		return v
	}
	return def
}

func kvDir(kv map[string]int, def int) int {
	for _, k := range []string{"dir", "s"} {
		if v, ok := kv[k]; ok {
			return v
		}
	}
	return def
}

// tagStep translates a tag into a motorStep for the shared executor.
// ok=false for unknown names and meaningless micro-moves. Values are
// clamped later by sanitizePlan; only unit translation happens here:
// turn degrees -> wheel command (turnDir calibration: ~90 deg in
// GAME_TURN_MS at +-90 mm/s).
func tagStep(t actTag) (motorStep, bool) {
	switch t.name {
	case "drive":
		return motorStep{A: "drive", L: t.kv["l"], R: t.kv["r"], Ms: kvMs(t.kv, 1000)}, true
	case "turn":
		deg := clampInt(t.kv["deg"], -360, 360)
		if deg == 0 {
			deg = 90 // bare [act:turn] means a quarter pivot, like the stunts
		}
		absDeg := deg
		if absDeg < 0 {
			absDeg = -absDeg
		}
		ms := absDeg * atoiDefault(env("GAME_TURN_MS", "1300"), 1300) / 90
		if ms < 200 {
			return motorStep{}, false // under ~15 degrees: noise, skip it
		}
		l, r := 90, -90
		if deg < 0 {
			l, r = -90, 90
		}
		return motorStep{A: "drive", L: l, R: r, Ms: ms}, true
	case "lift":
		return motorStep{A: "lift", S: kvDir(t.kv, 1), Ms: kvMs(t.kv, 1000)}, true
	case "head":
		return motorStep{A: "head", S: kvDir(t.kv, 1), Ms: kvMs(t.kv, 600)}, true
	case "wait":
		return motorStep{A: "wait", Ms: kvMs(t.kv, 500)}, true
	}
	for _, s := range actStuntNames {
		if s == t.name {
			return motorStep{A: s}, true
		}
	}
	return motorStep{}, false
}

// actTags extracts every tag from text, returning cleaned speech and
// the ordered motor steps (unknown tags silently swallowed - they can
// never be spoken, never executed).
func actTags(text string) (string, []motorStep) {
	var steps []motorStep
	cleaned := reActTag.ReplaceAllStringFunc(text, func(tag string) string {
		m := reActTag.FindStringSubmatch(tag)
		if m == nil {
			return " "
		}
		if st, ok := tagStep(parseActTag(m[1], m[2])); ok {
			steps = append(steps, st)
		}
		return " "
	})
	if len(steps) > motorMaxSteps {
		steps = steps[:motorMaxSteps]
	}
	return strings.TrimSpace(cleaned), steps
}

// trimPartialActTag drops a tag cut in half by an upstream stream death
// ("Sure, watch this [act:"), so brackets can never reach the speaker.
func trimPartialActTag(s string) string {
	if i := strings.LastIndexByte(s, '['); i >= 0 &&
		strings.HasPrefix(strings.ToLower(s[i:]), "[act") {
		return strings.TrimRight(s[:i], " ")
	}
	return s
}

// ---------- execution ----------

// actEpoch counts StopAction calls: a queued model plan that was waiting
// politely for the current stunt to end is cancelled when someone says
// "stop!" - stale promises must never move the robot afterwards.
var (
	actEpochMu sync.Mutex
	actEpochN  uint64
)

func bumpActEpoch() {
	actEpochMu.Lock()
	actEpochN++
	actEpochMu.Unlock()
}

func getActEpoch() uint64 {
	actEpochMu.Lock()
	defer actEpochMu.Unlock()
	return actEpochN
}

// fireActPlan runs a model-composed sequence on the shared motor runner:
// sanitizePlan clamps it first (speed, duration, step and time budgets),
// the runner speaks the honest dock refusal if needed and always ends
// with zero wheels. While another action runs the plan queues briefly -
// cancelled by any "stop!" that happens in the meantime.
func fireActPlan(steps []motorStep, src string) {
	if len(steps) == 0 {
		return
	}
	p := &motorPlan{Actions: steps}
	sanitizePlan(p)
	if len(p.Actions) == 0 {
		log.Printf("acttag: plan from %s fully dropped by sanitizer", src)
		return
	}
	a := motorAction(p)
	epoch := getActEpoch()
	if StartAction(a, "", false) == nil {
		log.Printf("acttag: %d-step plan fired by model (%s)", len(p.Actions), src)
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	go func() {
		for time.Now().Before(deadline) {
			time.Sleep(250 * time.Millisecond)
			if getActEpoch() != epoch {
				log.Printf("acttag: queued plan cancelled (stop)")
				return
			}
			if StartAction(a, "", false) == nil {
				log.Printf("acttag: queued plan fired after previous action ended")
				return
			}
		}
		log.Printf("acttag: queued plan expired unheard - dropped")
	}()
}
