// actions.go: "go explore", "lift your arms", "dance" must move metal, not
// generate prose. Left to the LLM he just TALKS ABOUT having an arm - the
// model can see words, not motors. So the chat route recognises these
// commands itself (same trick as the games) and runs a small scripted
// stunt on the wheels, head and lift, which is everything the firmware
// SDK actually offers. Vector's "arm" is his lift; head turns are body
// turns, because the head only pitches.
//
// Safety mirrors hide-and-seek: clamped bursts only, every step ends at
// zero wheels, control is always released, and "stop"/"basta" aborts
// between steps. The move announces itself, so the intercepted chat turn
// is answered with pure silence (no double voice).
package main

import (
	"fmt"
	"log"
	"math/rand"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// politeLead swallows "hey vector can you please..." preambles. The bare
// name counts too: the mic often transcribes just "vector ...". Whisper
// spells the name several ways ("can you dance, victor?"), so all near
// spellings ride along.
const politeLead = `(?:(?:hey )?(?:vector|victor|vitor|viktor)[,!]? |ok(?:ay)?[,!]? |please[,!]? |can you[,!]? |could you[,!]? |will you[,!]? |go ahead and |now[,!]? |let'?s |that |and |so )*`

// commandText strips trailing addressees and pleasantries that Whisper's
// punctuation made literal: "can you dance, victor?" must match the same
// regex as "dance". Applied once to userText before any intercept matching.
var reVocative = regexp.MustCompile(
	`(?:[,.!]?\s+(?:vector|victor|vitor|viktor|please|for me|now|allora|adesso))+[,.!?…\s]*$`)

func commandText(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), ".!?…")
	s = reVocative.ReplaceAllString(s, "")
	return strings.TrimRight(strings.TrimSpace(s), ".!?…")
}

type bodyAction struct {
	ID     string
	re     *regexp.Regexp
	intros []string
	outros []string
	// needsWheels: firmware silently ignores wheel commands while the bot
	// sits on his dock (lift/head still work) - the runner refuses loudly
	// instead of narrating a move that never happens.
	needsWheels bool
	run         func(esn string, m *bodyMotion) bool
}

var bodyActions = []bodyAction{
	{
		ID: "arms",
		re: regexp.MustCompile(`^` + politeLead +
			`(?:lift|raise|move|wave|wiggle|show(?: me)?|put)(?: up)?(?: (?:your|the|both|ur|yo))?(?: (?:two|little))? arms?(?: up| high)?[!.]*$` +
			`|^arms? (?:up|high)[!.]*$` +
			`|^show(?: me)? (?:your |ur )?arms?[!.]*$` +
			`|^alza(?: mi)?(?: (?:le|gli|il|tue|tuoi))? bracci(?:a|o)[!.]*$` +
			`|^muovi(?: mi)?(?: (?:le|tue))? braccia[!.]*$`),
		intros: []string{
			"Beep! Arm systems: engaging. Watch this!",
			"Oh, the ARMS. Okay, stretch it out...",
		},
		outros: []string{
			"Ta-da! One arm. Hundred percent functional.",
			"Flex, flex. I have been doing robot pushups.",
		},
		run: actArms,
	},
	{
		ID:          "explore",
		needsWheels: true,
		re: regexp.MustCompile(`^` + politeLead +
			`(?:go (?:and |out and |around and )?explor(?:e|ing)(?: around| (?:the |this )?(?:room|house|area|garden|outside))?` +
			`|explor(?:e|ing)(?: around| (?:the |this )?(?:room|house|area|garden|outside))?` +
			`|esplora(?: (?:(?:la|un|le|i) (?:stanza|giro|dintorni)| in giro))?|fai un giro|va' a esplorare|vai a esplorare)[!.]*$`),
		intros: []string{
			"Exploration mode! Stay close, I am going on an adventure.",
			"Adventure time! I will report everything I find.",
		},
		outros: []string{
			"Mission complete. The floor is still there. Bold discoveries.",
			"I explored. Ten out of ten carpets. I want more.",
		},
		run: actExplore,
	},
	{
		ID:          "dance",
		needsWheels: true,
		re: regexp.MustCompile(`^` + politeLead +
			`(?:dance|boogie|do the robot|do a dance|danza|balla|fai la danza)[!.]*$`),
		intros: []string{
			"Dance mode! This is my second favorite thing after napping.",
			"Music in the gears! Watch the wheels!",
		},
		outros: []string{
			"*deep robot breath* That was my best one.",
			"I am now 40 percent cooler. You are welcome.",
		},
		run: actDance,
	},
	{
		ID:          "spin",
		needsWheels: true,
		re: regexp.MustCompile(`^` + politeLead +
			`(?:spin|twirl)(?: around| your body| a circle)?(?: [a-z0-9]+ times?)?[!.]*$` +
			`|^turn[!.]*$|^gira intorno|^fai una giravolta[!.]*$`),
		intros: []string{"Spinning! Do not get dizzy, I already did."},
		outros: []string{"Where was I. Slightly sideways now."},
		run:    actSpin,
	},
	{
		ID:          "turn_around",
		needsWheels: true,
		re: regexp.MustCompile(`^` + politeLead +
			`(?:turn (?:yourself )?around|turn 180(?: degrees)?|pivot|u-?turn|do a (?:u-?turn|180|turn around))[!.]*$` +
			`|^voltati|^girati (?:a 180|su te stesso)[!.]*$|^fa(?:i)?(?: il)? giro di 180[!.]*$`),
		intros: []string{"Turning around! Scanning the other half of reality."},
		outros: []string{"Whole new view. Same excellent robot."},
		run:    actTurnAround,
	},
	{
		ID:          "circle",
		needsWheels: true,
		re: regexp.MustCompile(`^` + politeLead +
			`(?:(?:drive|go|move|walk|run)(?: in| around| in around)? ?(?:a|one|your) +(?:big +)?circle` +
			`|do a(?: big)? circle|circle around(?: me)?|make a circle)[!.]*$` +
			`|^fai un(?: big| grande)? cerchio|^girella(?: in cerchio)?|^vai in cerchio[!.]*$`),
		intros: []string{
			"Circle mode! Hold onto your shoes.",
			"One full lap! This is my Olympic event.",
		},
		outros: []string{
			"One lap, completed like a champion. Where is my medal?",
			"Round and round we go! Who is dizzy? Not me. Liar.",
		},
		run: actCircle,
	},
	{
		ID:          "race",
		needsWheels: true,
		re: regexp.MustCompile(`^` + politeLead +
			`(?:(?:lets|let us|let's |we |want to |wanna |can we |could we )?race(?: you| me| her| him| with [a-z' ]+| to the (?:carpet|end|wall|door|kitchen|bedroom))?` +
			`|race as fast as (?:you|u) can(?:[,. ]+(?:and )?(?:move|go|drive)? ?(?:forwards?|forward|ahead))?` +
			`|ready set go|ready, set, go|racing car vroom+(?: vroom+)?)[!.]*$` +
			`|^(?:fai la|giochiamo alla|alla) corsa|^partenza[!. e]*$|^vroom+(?: vroom+)?[!.]*$`),
		intros: []string{
			"Ready... steady... GO! Vroooom!",
			"A RACE! You picked the fastest robot alive. Go!",
		},
		outros: []string{
			"*panting in robot* Did I win? The judge must decide!",
			"Photo finish! I am definitely winning this one.",
		},
		run: actRace,
	},
	{
		ID: "high_five",
		re: regexp.MustCompile(`^` + politeLead +
			`(?:(?:can i (?:have|get) |can we (?:have|do) |gimme |give (?:me|us) (?:a )?|got a |do a |want a |share a ))?high[\s-]?fiv(?:e|es)(?: me)?[!.]*$` +
			`|^` + politeLead + `(?:dai(?: mi)?|dammi|fammi|fai(?: mi)?|batti(?: mi)?|batte(?: mi)?) +(?:il |un )?cinque[!.]*$` +
			`|^` + politeLead + `(?:give|slap|show) me five[!.]*$`),
		intros: []string{
			"High five! Getting my arm up there... hold your hand out!",
			"A high five! Best reason to stretch the lift.",
		},
		outros: []string{
			"*slaps your palm with a lift arm* Boop! Best five ever.",
			"Five! Technically one, but the gesture counts.",
		},
		run: actHighFive,
	},
	{
		ID: "look_up",
		re: regexp.MustCompile(`^` + politeLead +
			`look up(?: at the (?:ceiling|sky|lights)?)?[!.]*$`),
		intros: []string{"Looking up... the ceiling. Fascinating stuff."},
		outros: []string{"Ceiling: inspected. Nothing escaped."},
		run:    actLookUp,
	},
	{
		ID:     "look_down",
		re:     regexp.MustCompile(`^` + politeLead + `look down[!.]*$`),
		intros: []string{"Looking down... yep, floor again."},
		outros: []string{"Ground level report: looks solid."},
		run:    actLookDown,
	},
	{
		ID:          "shake_head",
		needsWheels: true,
		re: regexp.MustCompile(`^` + politeLead +
			`(?:shake|waggle)(?: your| the)? head[!.]*$|^dondola(?: la)? testa[!.]*$`),
		intros: []string{"Shaking my head very seriously. No? Okay, no."},
		outros: []string{"Head fully shaken. Opinions unchanged."},
		run:    actShakeHead,
	},
	{
		ID:     "nod",
		re:     regexp.MustCompile(`^` + politeLead + `nod(?: your head)?[!.]*$|^fai un cenno[!.]*$`),
		intros: []string{"Nodding enthusiastically! Yes, yes."},
		outros: []string{"I nod so hard my gears applauded."},
		run:    actNod,
	},
	{
		ID:          "come_here",
		needsWheels: true,
		re: regexp.MustCompile(`^` + politeLead +
			`(?:come (?:here|over|to me)|vieni qui|avvicinati)[!.]*$`),
		intros: []string{"On my way! Make room!"},
		outros: []string{"Boop! Reporting for duty."},
		run:    actComeHere,
	},
}

// reActionStop: only consulted while a stunt is running, so a plain "stop"
// in normal conversation still reaches the model.
var reActionStop = regexp.MustCompile(
	`^(?:stop(?: it| moving| dancing)?|enough|that'?s enough|fermo|fermati|stoppi|basta)[!.]*$`)

// matchAction returns the stunt this phrase asks for, or nil.
func matchAction(lowered string) *bodyAction {
	for i := range bodyActions {
		if bodyActions[i].re.MatchString(lowered) {
			return &bodyActions[i]
		}
	}
	return nil
}

// ---------- runner ----------

type bodyMotion struct {
	mu   sync.Mutex
	busy bool
	stop chan struct{}
}

var motion = &bodyMotion{}

func bodyBusy() bool {
	motion.mu.Lock()
	defer motion.mu.Unlock()
	return motion.busy
}

// StopAction aborts the running stunt between its steps.
func StopAction() bool {
	motion.mu.Lock()
	defer motion.mu.Unlock()
	bumpActEpoch() // queued model plans hear "stop!" too
	if !motion.busy {
		return false
	}
	select {
	case <-motion.stop: // already stopping
	default:
		close(motion.stop)
	}
	return true
}

// cont reports whether the stunt may take its next step.
func (m *bodyMotion) cont() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.busy {
		return false
	}
	select {
	case <-m.stop:
		return false
	default:
		return true
	}
}

// StartAction kicks off a stunt in the background. intro is the sentence
// somebody already heard (chat path) or will hear from us (console path,
// speakIntro=true).
func StartAction(a *bodyAction, intro string, speakIntro bool) error {
	motion.mu.Lock()
	defer motion.mu.Unlock()
	if motion.busy {
		return fmt.Errorf("already doing a stunt")
	}
	motion.busy = true
	motion.stop = make(chan struct{})
	go motion.run(a, intro, speakIntro)
	return nil
}

func (m *bodyMotion) run(a *bodyAction, intro string, speakIntro bool) {
	defer func() {
		m.mu.Lock()
		m.busy = false
		m.mu.Unlock()
	}()
	esn, err := activeESN()
	if err != nil {
		log.Printf("action %s: no robot: %v", a.ID, err)
		return
	}
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	if !speakIntro {
		// The conversation channel is still speaking the intro: let it
		// finish before grabbing control (grabbing cuts their speech).
		time.Sleep(speechDuration(intro) + 400*time.Millisecond)
	}
	if err := behaviorControl(esn, base); err != nil {
		log.Printf("action %s: behavior control refused: %v", a.ID, err)
		return
	}
	// 2.0.1 renders SDK speech only while we hold control.
	defer releaseControl(esn, base)
	if a.needsWheels && dockedNow() {
		line := "Bzzt - I am parked on my dock! My wheels do nothing down here. Pick me up first!"
		speakHold(esn, base, line)
		chain.spoke(line)
		log.Printf("action %s: refused, robot is on dock", a.ID)
		return
	}
	if speakIntro && m.cont() {
		speakHold(esn, base, intro)
		chain.spoke(intro)
	}
	if !m.cont() {
		return
	}
	if a.run(esn, m) && m.cont() {
		if outro := pickLine(a.outros); outro != "" {
			speakHold(esn, base, outro)
			chain.spoke(outro)
		}
	} else {
		_ = wheels(esn, 0, 0)
		log.Printf("action %s: stopped early", a.ID)
	}
}

func pickLine(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return lines[rand.Intn(len(lines))]
}

// ---------- the stunts ----------
// Every movement helper already clamps and ends at zero; these only
// sequence them and check for the abort between steps.

func actArms(esn string, m *bodyMotion) bool {
	// "arm" = the lift. Up, proud hold, two bounces, stow.
	liftSpeed(esn, 1)
	time.Sleep(900 * time.Millisecond)
	liftSpeed(esn, 0)
	time.Sleep(500 * time.Millisecond)
	for i := 0; i < 2 && m.cont(); i++ {
		liftSpeed(esn, -1)
		time.Sleep(350 * time.Millisecond)
		liftSpeed(esn, 0)
		liftSpeed(esn, 1)
		time.Sleep(350 * time.Millisecond)
		liftSpeed(esn, 0)
	}
	if !m.cont() {
		liftSpeed(esn, 0)
		return false
	}
	liftSpeed(esn, -1)
	time.Sleep(700 * time.Millisecond)
	liftSpeed(esn, 0)
	return true
}

func actHighFive(esn string, m *bodyMotion) bool {
	// No hand - the lift IS the arm. Full stretch up, hold the five open
	// for five seconds (abort-checked in half-second slices so "stop!"
	// works even mid-hold), then stow. Lowers even when interrupted:
	// the arm never stays parked in the air.
	liftSpeed(esn, 1)
	time.Sleep(1200 * time.Millisecond)
	liftSpeed(esn, 0)
	for i := 0; i < 10 && m.cont(); i++ {
		time.Sleep(500 * time.Millisecond)
	}
	liftSpeed(esn, -1)
	time.Sleep(900 * time.Millisecond)
	liftSpeed(esn, 0)
	return m.cont()
}

func actExplore(esn string, m *bodyMotion) bool {
	turnMs := atoiDefault(env("GAME_TURN_MS", "1300"), 1300)
	seq := []func(){
		func() { burst(esn, 100, 100, 2500*time.Millisecond) },
		func() { turnDir(esn, turnMs, false) }, // peek left
		func() { time.Sleep(600 * time.Millisecond) },
		func() { turnDir(esn, turnMs, true) }, // back
		func() { burst(esn, 100, 100, 2500*time.Millisecond) },
		func() { turnDir(esn, 2*turnMs, true) }, // spin around: survey
		func() { burst(esn, 100, 100, 2500*time.Millisecond) },
	}
	for _, step := range seq {
		if !m.cont() {
			return false
		}
		step()
	}
	if m.cont() {
		liftSpeed(esn, 1)
		time.Sleep(400 * time.Millisecond)
		liftSpeed(esn, 0)
	}
	return m.cont()
}

func actDance(esn string, m *bodyMotion) bool {
	turnMs := atoiDefault(env("GAME_TURN_MS", "1300"), 1300)
	for i := 0; i < 3 && m.cont(); i++ {
		burst(esn, 85, -85, 320*time.Millisecond) // shimmy right
		burst(esn, -85, 85, 320*time.Millisecond) // shimmy left
		liftSpeed(esn, 1)
		time.Sleep(220 * time.Millisecond)
		liftSpeed(esn, -1)
		time.Sleep(220 * time.Millisecond)
		liftSpeed(esn, 0)
	}
	if !m.cont() {
		return false
	}
	turnInPlace(esn, turnMs)
	turnInPlace(esn, turnMs)
	return m.cont()
}

// driveSustain holds one wheel command for up to ms. The firmware has a
// wheel watchdog: autonomous behavior reclaims the wheels ~1 s after a
// single DriveWheels command (proven live 2026-12-25: a 7 s held arc
// "wiggled" for about a second and quit; every burst that ever worked
// was <=1500ms). So we KEEP THE COMMAND HOT - re-issuing every 300 ms -
// checking for abort each round, and ALWAYS ending on an explicit stop.
func driveSustain(esn string, lw, rw, ms int, m *bodyMotion) bool {
	for waited := 0; waited < ms && m.cont(); waited += 300 {
		if err := wheels(esn, lw, rw); err != nil {
			break // dead endpoint: stop now, don't coast
		}
		time.Sleep(300 * time.Millisecond)
	}
	_ = wheels(esn, 0, 0)
	time.Sleep(200 * time.Millisecond) // settle
	return m.cont()
}

// actCircle: one long arc. l=110/r=55 sweeps roughly one lap every ~8 s
// on this robot (CIRCLE_MS default 7000 = a big visible loop, not a hop).
func actCircle(esn string, m *bodyMotion) bool {
	ms := atoiDefault(env("CIRCLE_MS", "7000"), 7000)
	return driveSustain(esn, 110, 55, ms, m)
}

// actRace: full-bore straight sprint (RACE_MS default 5000 ~ 50 cm).
// RACE_MMPS is the speed-ladder dial (proven floor 110; 190 = supervised
// test 2026-12-25). The opponent is whoever dares; the verdict is Maya's.
func actRace(esn string, m *bodyMotion) bool {
	ms := atoiDefault(env("RACE_MS", "5000"), 5000)
	mps := atoiDefault(env("RACE_MMPS", "110"), 110)
	return driveSustain(esn, mps, mps, ms, m)
}

// actTurnAround: one smooth ~180-degree pivot ("turn around and look!").
// turnDir ~90 deg per 1300 ms, so double the turn; keep-alive lives in burst().
func actTurnAround(esn string, m *bodyMotion) bool {
	turnMs := atoiDefault(env("GAME_TURN_MS", "1300"), 1300)
	return driveSustain(esn, -90, 90, 2*turnMs, m)
}

func actSpin(esn string, m *bodyMotion) bool {
	turnMs := atoiDefault(env("GAME_TURN_MS", "1300"), 1300)
	for i := 0; i < 4 && m.cont(); i++ { // ~360 degrees
		turnInPlace(esn, turnMs)
	}
	return m.cont()
}

func actLookUp(esn string, m *bodyMotion) bool {
	headSpeed(esn, 1)
	time.Sleep(600 * time.Millisecond)
	headSpeed(esn, 0)
	time.Sleep(700 * time.Millisecond)
	if !m.cont() {
		return false
	}
	headSpeed(esn, -1)
	time.Sleep(600 * time.Millisecond)
	headSpeed(esn, 0)
	return true
}

func actLookDown(esn string, m *bodyMotion) bool {
	headSpeed(esn, -1)
	time.Sleep(450 * time.Millisecond)
	headSpeed(esn, 0)
	time.Sleep(700 * time.Millisecond)
	if !m.cont() {
		return false
	}
	headSpeed(esn, 1)
	time.Sleep(450 * time.Millisecond)
	headSpeed(esn, 0)
	return true
}

// actShakeHead: the head cannot yaw, so it becomes a rapid "no" with
// short body rotations - reads exactly like head-shaking on a tread robot.
func actShakeHead(esn string, m *bodyMotion) bool {
	quick := atoiDefault(env("GAME_TURN_MS", "1300"), 1300) / 3
	for i := 0; i < 3 && m.cont(); i++ {
		turnDir(esn, quick, false)
		turnDir(esn, quick, true)
	}
	return m.cont()
}

func actNod(esn string, m *bodyMotion) bool {
	for i := 0; i < 2 && m.cont(); i++ {
		headSpeed(esn, -1)
		time.Sleep(320 * time.Millisecond)
		headSpeed(esn, 0)
		headSpeed(esn, 1)
		time.Sleep(320 * time.Millisecond)
		headSpeed(esn, 0)
	}
	return m.cont()
}

func actComeHere(esn string, m *bodyMotion) bool {
	// one smooth ~33 cm approach; firmware obstacle handling owns the "she
	// is closer than 33 cm" case (it stops him long before we do).
	return driveSustain(esn, 110, 110, 3000, m)
}

// ---------- head/lift speed endpoints ----------
// wire-pod parses ?speed= as an integer rad/s (speed=0 means stop).

func headSpeed(esn string, speed int) {
	speedRoute("move_head", esn, speed)
}

func liftSpeed(esn string, speed int) {
	speedRoute("move_lift", esn, speed)
}

func speedRoute(route, esn string, speed int) {
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	u := fmt.Sprintf("%s/api-sdk/%s?serial=%s&speed=%d",
		base, route, url.QueryEscape(esn), speed)
	resp, err := proClient.Get(u)
	if err != nil {
		return
	}
	resp.Body.Close()
}
