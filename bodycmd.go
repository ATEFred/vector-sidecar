// bodycmd.go: free-form physical orders - "move forwards as fast as you
// can" - that no regex stunt registry will ever fully cover. The LLM
// becomes the motor CORTEX (turns words into a tiny JSON plan plus the
// spoken line) and this file is the SPINAL CORD: it validates and clamps
// every step before a single motor moves. The model never talks to the
// robot directly and never rambles prose about "not having a body".
//
// The plan schema is deliberately microscopic (drive/lift/head/wait):
// small schemas get small, well-formed JSON even from small models, and
// everything the firmware SDK offers fits inside it.
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ---------- trigger: is this turn a physical order at all? ----------
//
// The command must START (after the usual politeLead preambles) with a
// motion verb, and must not be a question about motion: "move forward"
// is an order, "how fast can you move?" is small talk that deserves the
// model. The regex stunt fast path still wins when it matches (zero LLM
// latency); this is the catch-all behind it.

var reBodyCmd = regexp.MustCompile(`^` + politeLead +
	`(?:mov(?:e|ing)|roll|drive|run|rush(?:es)?|race|racing|vroom+|hurried?|hurry|creep|zoom|speed up|scoot|go|back up|spin|twirl|rotat\w+|turn|advanc\w+|approach|chase|find|look for|search\w*|hunt\w*|cerca\w*|trova\w*|follow|catch|come (?:here|over|to)|shak\w+|wiggle|bounc\w+|hop|jump|nod|wave|part(?:y|ie)|lift|rais\w+|lower|stretch|flex|look (?:up|down|left|right|around)|tilt|muov[ia]\w*|muoviti|vai|vada|corri|scatt\w+|gir(?:e|ati|a)|rovolt\w+|rotol\w+|cammin\w+|alz\w+|abbass\w+|sal[tt]\w*|ball[ae]\w*)\b`)

// reCmdIdiom: phrases that merely wear a motion verb ("go on!", "come
// on") - checked against the remainder after the polite lead, so
// "go ahead and drive" still counts (the lead eats "go ahead and ").
// Questions need no list: the command regex must match a motion verb at
// the START, and "how fast can you go" starts with "how".
var reCmdIdiom = regexp.MustCompile(`^(?:go on|go ahead|come on|come in|turn on|turn off|look here|wait a second|go to sleep|go to bed|find out|cerca di|prova a)\b`)

var reLeadOnly = regexp.MustCompile(`^` + politeLead)

func looksPhysical(s string) bool {
	if !reBodyCmd.MatchString(s) {
		return false
	}
	rest := strings.TrimPrefix(s, reLeadOnly.FindString(s))
	return !reCmdIdiom.MatchString(rest)
}

// ---------- the plan ----------

type motorStep struct {
	A  string `json:"a"`
	L  int    `json:"l"`
	R  int    `json:"r"`
	S  int    `json:"s"`
	Ms int    `json:"ms"`
}

type motorPlan struct {
	Say     string      `json:"say"`
	Done    string      `json:"done"`
	Actions []motorStep `json:"actions"`
}

const motorSysPrompt = `You are the motor planner of Vector, a small wheeled toy robot. His body:
- two drive wheels: {"a":"drive","l":-190..190,"r":-190..190,"ms":100..5000} speed in mm/s for milliseconds (~110 = brisk walk, up to 190 only when speed IS the point: race, zoom, hurry); both positive = forward, equal and opposite = spin in place, l!=r = smooth arc (e.g. l:110 r:55 circles gently)
- a lift arm (NOT a human arm): {"a":"lift","s":-1|0|1,"ms":100..2500} -1 down, 1 up, 0 stop
- a head that only pitches: {"a":"head","s":-1|0|1,"ms":100..2000}
- {"a":"wait","ms":100..3000} to pause
- CANNED STUNTS (no other fields needed, use these for play verbs instead of hand-rolled wheels): {"a":"race"} full-throttle sprint, {"a":"circle"} one big visible loop, {"a":"spin"} rotate 360, {"a":"turn_around"} pivot 180 (facing the other way, to look elsewhere), {"a":"dance"}, {"a":"come_here"} approach, {"a":"explore"} roam-and-survey (also the answer to "find X"/"where is X"), {"a":"high_five"} lift-arm five, {"a":"arms"} flex, {"a":"look_up"} raise head and arm skyward, {"a":"look_down"}, {"a":"nod"} say yes, {"a":"shake_head"} say no
A long request deserves a long drive: crossing the room is about 4000-5000 ms at full speed, one circle is a {"a":"circle"} or one long curved drive, NOT eight tiny ones.
Reply with EXACTLY one JSON object, no markdown, no prose:
{"say":"<max 12 words, playful tiny-robot voice, same language as the request>","done":"<max 8 words said after finishing, or empty string>","actions":[...]}
Max 8 actions. If the request is impossible for a wheeled robot with a small lift (jump, backflip, walk, grab, pick up, climb): {"say":"<short witty in-character decline>","done":"","actions":[]}.`

// motorMs caps, per action type - trust nothing the model returns.
var motorMs = map[string][2]int{
	"drive": {100, 5000},
	"lift":  {100, 2500},
	"head":  {100, 2000},
	"wait":  {100, 3000},
}

const (
	motorMaxSteps    = 12
	motorMaxTotalMs  = 20000
	motorSpeedLimit  = 190 // matches motion.go's raised ladder ceiling
	motorSayMaxRunes = 160
)

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// llmStunts: the canned stunts the motor planner may invoke with a bare
// {"a":"<id>"}, so Maya can phrase anything she likes ("race the other
// robot, vroom!") and the LLM maps it onto the REAL stunt - the executor
// calls the exact same run functions the regex fast-path uses, so intro
// lines differ but physics never do. budget = conservative runtime
// estimate charged against the plan's total-time budget.
var llmStunts = map[string]struct {
	run    func(string, *bodyMotion) bool
	needsW bool
	budget int
}{
	"race":        {actRace, true, 8000},
	"circle":      {actCircle, true, 9000},
	"spin":        {actSpin, true, 7000},
	"turn_around": {actTurnAround, true, 5000},
	"dance":       {actDance, true, 7000},
	"come_here":   {actComeHere, true, 5000},
	"explore":     {actExplore, true, 15000},
	"high_five":   {actHighFive, false, 8000},
	"arms":        {actArms, false, 6000},
	"look_up":     {actLookUp, false, 3000},
	"look_down":   {actLookDown, false, 3000},
	"nod":         {actNod, false, 4000},
	"shake_head":  {actShakeHead, true, 4000},
}

// sanitizePlan enforces the schema the prompt only requests: unknown
// actions dropped, values clamped, steps and total time capped, the
// spoken line always usable (firmware treats an empty reply as failure).
func sanitizePlan(p *motorPlan) {
	if len(p.Actions) > motorMaxSteps {
		p.Actions = p.Actions[:motorMaxSteps]
	}
	kept := p.Actions[:0]
	total := 0
	for _, s := range p.Actions {
		if st, ok := llmStunts[s.A]; ok {
			if total+st.budget > motorMaxTotalMs {
				break
			}
			total += st.budget
			s.Ms, s.L, s.R, s.S = 0, 0, 0, 0
			kept = append(kept, s)
			continue
		}
		lim, ok := motorMs[s.A]
		if !ok {
			continue
		}
		s.Ms = clampInt(s.Ms, lim[0], lim[1])
		if total+s.Ms > motorMaxTotalMs {
			break // plan runs out of time budget: stop where we are
		}
		total += s.Ms
		switch s.A {
		case "drive":
			s.L = clampInt(s.L, -motorSpeedLimit, motorSpeedLimit)
			s.R = clampInt(s.R, -motorSpeedLimit, motorSpeedLimit)
		default:
			s.L, s.R = 0, 0
			s.S = clampInt(s.S, -1, 1)
		}
		kept = append(kept, s)
	}
	p.Actions = kept
	if r := []rune(p.Say); len(r) > motorSayMaxRunes {
		p.Say = string(r[:motorSayMaxRunes])
	}
	if strings.TrimSpace(p.Say) == "" {
		p.Say = "Motor circuits: lit. Watching this one closely!"
	}
	if r := []rune(p.Done); len(r) > 120 {
		p.Done = string(r[:120])
	}
}

// parseMotorPlan accepts what llama.cpp actually emits: bare JSON,
// fenced JSON, or JSON buried in one sentence of chaff.
func parseMotorPlan(content string) (*motorPlan, error) {
	content = stripTags(content)
	i, j := strings.Index(content, "{"), strings.LastIndex(content, "}")
	if i < 0 || j <= i {
		return nil, errBadUpstream
	}
	var p motorPlan
	if json.Unmarshal([]byte(content[i:j+1]), &p) != nil {
		return nil, errBadUpstream
	}
	sanitizePlan(&p)
	return &p, nil
}

// planMotor asks gufo (the cortex) for a movement plan. ~1-5 s. Var: tests stub it.
var planMotor = func(order string) (*motorPlan, error) {
	body := map[string]any{
		"model":                env("MODEL", "Qwen3.8 Flash Next"),
		"max_tokens":           400,
		"temperature":          0.3,
		"stream":               false,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
		"messages": []map[string]string{
			{"role": "system", "content": motorSysPrompt},
			{"role": "user", "content": order},
		},
	}
	bb, _ := json.Marshal(body)
	up := strings.TrimRight(env("UPSTREAM", "http://llm-server:8080"), "/") + "/v1/chat/completions"
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Post(up, "application/json", bytes.NewReader(bb))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(raw, &out) != nil || len(out.Choices) == 0 {
		return nil, errBadUpstream
	}
	return parseMotorPlan(out.Choices[0].Message.Content)
}

// ---------- execution ----------

// motorAction wraps a plan as a bodyAction: same runner, same stop
// channel, same "always release control" guarantees as the regex stunts.
func motorAction(p *motorPlan) *bodyAction {
	a := &bodyAction{ID: "llm-motor", run: func(esn string, m *bodyMotion) bool {
		for _, s := range p.Actions {
			if !m.cont() {
				return false
			}
			if st, ok := llmStunts[s.A]; ok {
				if !st.run(esn, m) {
					return false
				}
				continue
			}
			switch s.A {
			case "drive":
				burst(esn, s.L, s.R, time.Duration(s.Ms)*time.Millisecond)
			case "lift":
				liftSpeed(esn, s.S)
				time.Sleep(time.Duration(s.Ms) * time.Millisecond)
				liftSpeed(esn, 0)
			case "head":
				headSpeed(esn, s.S)
				time.Sleep(time.Duration(s.Ms) * time.Millisecond)
				headSpeed(esn, 0)
			case "wait":
				time.Sleep(time.Duration(s.Ms) * time.Millisecond)
			}
		}
		_ = wheels(esn, 0, 0)
		return m.cont()
	}}
	if d := strings.TrimSpace(p.Done); d != "" {
		a.outros = []string{d}
	}
	for _, s := range p.Actions {
		if s.A == "drive" {
			a.needsWheels = true
			break
		}
		if st, ok := llmStunts[s.A]; ok && st.needsW {
			a.needsWheels = true
			break
		}
	}
	return a
}

// planner/executor seams for tests
var (
	startActionFn  = StartAction
	motorRobotSay  = func(esn, text string) { robotSay(esn, env("WIREPOD_URL", "http://wire-pod:8080"), text) }
	motorESN       = activeESN
	motorPlacehldr = []string{
		"Ooh, a maneuver! Let me figure out my limbs...",
		"Motor circuits computing! One moment...",
	}
)

// serveMotorOrder handles one intercepted free-form physical command.
// Returns true when the turn was served here (caller must not proxy).
//
// The FIRST BYTE must be fast: the firmware's voice window times out while
// the cortex thinks (worst case 12 s), and a reply that lands after the
// window dies can leave the robot's conversation state confused (observed
// as "ignores everything" until a restart). So we serve a spoken
// placeholder immediately and think in the background.
func serveMotorOrder(w http.ResponseWriter, raw []byte, userText string) bool {
	chain.note(userText)
	placeholder := pickLine(motorPlacehldr)
	serveLine(w, raw, placeholder)
	go decideMotorOrder(userText, placeholder)
	return true
}

// decideMotorOrder: plan, then execute, decline, or admit - all spoken
// over the SDK after the placeholder has finished.
func decideMotorOrder(userText, placeholder string) {
	time.Sleep(speechDuration(placeholder) + 300*time.Millisecond) // let him finish talking
	plan, err := planMotor(userText)
	if err != nil {
		log.Printf("bodycmd: planner failed for %q: %v", truncateStr(userText, 48), err)
		line := "Bzzt. My motor planner jammed on that one. Say it shorter?"
		if esn, e := motorESN(); e == nil {
			motorRobotSay(esn, line)
			chain.spoke(line)
		}
		return
	}
	if len(plan.Actions) == 0 {
		log.Printf("bodycmd: polite decline for %q", truncateStr(userText, 48))
		if esn, e := motorESN(); e == nil {
			motorRobotSay(esn, plan.Say)
			chain.spoke(plan.Say)
		}
		return
	}
	// Docks swallow wheel commands silently: never promise a drive that
	// cannot happen (live bug 2026-12-25: "Zoomies engaged!" + zero motion).
	if dockedNow() {
		for _, s := range plan.Actions {
			if s.A == "drive" {
				log.Printf("bodycmd: on dock, drive refused for %q", truncateStr(userText, 48))
				line := "I would love to, but I am parked on my dock and my wheels go nowhere down here! Pick me up first!"
				if esn, e := motorESN(); e == nil {
					motorRobotSay(esn, line)
					chain.spoke(line)
				}
				return
			}
		}
	}
	if err := startActionFn(motorAction(plan), placeholder, false); err != nil {
		log.Printf("bodycmd: start refused (%v)", err)
		return
	}
	log.Printf("bodycmd: %d step(s) for %q planned async",
		len(plan.Actions), truncateStr(userText, 48))
}
