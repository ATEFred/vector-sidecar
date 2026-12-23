// games.go: hide-and-seek. The LLM stays the commentator; this is a
// deterministic controller: count out, spin-scan with vision peeks,
// approach when a child is visible, cheer on success, give up gracefully.
// Runs under held behavior control, ends with wheels stopped + released.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/url"
	"regexp"
	"sync"
	"time"
)

// Voice commands caught on the CHAT path (the firmware sometimes sends
// game phrases through its chit-chat pipeline, which wire-pod never checks
// custom intents for). Tolerant of STT wobble; deliberately narrow.
var (
	reGameVoiceStart = regexp.MustCompile(`hide.{0,4}and.{0,4}s[ae]?ek|hide\s*seek|nascondino`)
	reGameVoiceStop  = regexp.MustCompile(`stop\s+(playing|the\s+game|searching|it)|game\s+over|gioco\s+finito`)
)

type hideSeek struct {
	mu      sync.Mutex
	running bool
	abort   chan struct{}
	status  string
}

var hs = &hideSeek{}

// hsBusy reports whether a game currently owns the robot's voice.
func hsBusy() bool {
	running, _ := hs.Snapshot()
	return running
}

// gameStep is the pure brain: given what the last peek saw, what next?
type gameStep int

const (
	stepTurn gameStep = iota
	stepApproach
	stepFound
	stepWander
	stepGiveUp
)

func decideStep(scan int, maxScans int, visible bool) gameStep {
	switch {
	case visible:
		return stepApproach
	case scan >= maxScans:
		return stepGiveUp
	case scan%2 == 0:
		return stepWander
	default:
		return stepTurn
	}
}

// StartHideSeek launches the game if idle. Non-blocking.
func StartHideSeek() error {
	esn, err := activeESN()
	if err != nil {
		return err
	}
	hs.mu.Lock()
	if hs.running {
		hs.mu.Unlock()
		return fmt.Errorf("already playing")
	}
	hs.running = true
	hs.abort = make(chan struct{})
	hs.status = "counting"
	hs.mu.Unlock()
	log.Printf("hide-seek: START requested")

	go runHideSeek(esn)
	return nil
}

func StopGame() {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.running {
		close(hs.abort)
		hs.running = false
		hs.status = "stopped"
	}
}

func (g *hideSeek) setStatus(s string) {
	g.mu.Lock()
	g.status = s
	g.mu.Unlock()
}

func (g *hideSeek) Snapshot() (bool, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.running, g.status
}

func (g *hideSeek) aborted() bool {
	select {
	case <-g.abort:
		return true
	default:
		return false
	}
}

// hidePrompt deliberately asks the model to DESCRIBE FIRST (a bare
// "is a child there?" question biases VLMs toward yes - it found a child
// "behind a giant person holding the controller" live, where the child was
// the controller-holding adult). Child vs adult is separated so grown-ups
// get teased instead of hugged.
const hidePrompt = `Vector the robot plays hide-and-seek and searches for a small CHILD. This is his low floor camera.
Look carefully, then answer ONLY this JSON:
{"sees":"who or what you actually see, few words","child":true|false,"adult":true|false,"side":"left|center|right"}
Rules:
- child=true ONLY if a small human kid is clearly visible (face, head or torso). 
- A grown-up, a toy, a picture of a kid, or an empty room => child=false.
- Most frames have NO child in them. If you are not sure, child=false.
- side is where the CHILD is; if no child, side=center.`

type hideSight struct {
	Sees  string `json:"sees"`
	Child bool   `json:"child"`
	Adult bool   `json:"adult"`
	Side  string `json:"side"`
}

func parseHideSight(txt string) hideSight {
	var s hideSight
	if m := reBrace.FindString(txt); m != "" {
		_ = json.Unmarshal([]byte(m), &s)
	}
	return s
}

func peekForChild() hideSight {
	sight := hideSight{}
	frame, err := vis.peekFrame()
	if err != nil {
		log.Printf("hide-seek: peek failed: %v", err)
		return sight
	}
	txt, err := vis.askVLM(frame, hidePrompt)
	if err != nil {
		log.Printf("hide-seek: VLM failed: %v", err)
		return sight
	}
	s := parseHideSight(txt)
	// Keep the conversation caption CURRENT during the game, otherwise a
	// pre-game glance ("a giant person holding a controller") is what he
	// quotes back minutes later, mid-search.
	if s.Sees != "" {
		vis.mu.Lock()
		vis.last = scene{At: time.Now(), Child: s.Child, Adult: s.Adult,
			Activity: s.Sees, Summary: "Right now I see: " + s.Sees}
		vis.lastPeek = time.Now()
		vis.mu.Unlock()
	}
	log.Printf("hide-seek: sees=%q child=%v adult=%v side=%s", s.Sees, s.Child, s.Adult, s.Side)
	return s
}

// sayHolding speaks while holding behavior control. Control is RE-ASSUMED
// before every line: wire-pod's own KGSim grabs+releases control for its
// replies (and for the no-audio intent whenever a wake window expires
// without speech - constant during a game), which silently voids our hold
// and makes SayText disappear. Re-assuming is cheap and idempotent; a
// one-shot hold at game start cannot be trusted.
func sayHolding(esn, text string) {
	log.Printf("hide-seek: saying %q", truncateStr(text, 70))
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	if err := behaviorControl(esn, base); err != nil {
		log.Printf("hide-seek: re-assume control failed: %v", err)
	}
	// assume_behavior_control answers "success" BEFORE the grant lands;
	// speaking immediately races it and the line is silently dropped
	// (live: kid heard the tease but not the announcement or Ready).
	time.Sleep(600 * time.Millisecond)
	u := base + "/api-sdk/say_text?serial=" + url.QueryEscape(esn) + "&text=" + url.QueryEscape(text)
	resp, err := proClient.Get(u)
	if err == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 256))
		resp.Body.Close()
	}
	time.Sleep(speechDuration(text))
}

func runHideSeek(esn string) {
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	defer func() {
		wheels(esn, 0, 0)
		releaseControl(esn, base)
		_ = wake(esn, base) // ears open after the game, so she can gloat at him
		hs.mu.Lock()
		hs.running = false
		hs.status = "idle"
		hs.mu.Unlock()
		log.Printf("hide-seek: ended")
	}()

	// The trigger usually arrives mid-conversation (she just said the magic
	// words): behavior control can be refused while the robot is still
	// handling that request, so retry for a few seconds.
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if hs.aborted() {
			return
		}
		if err = behaviorControl(esn, base); err == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		hs.setStatus("error: could not take control: " + err.Error())
		log.Printf("hide-seek: took 5 tries, could not get control: %v", err)
		return
	}
	log.Printf("hide-seek: behavior control acquired")

	names := mem.Names()
	who := "my friend"
	if len(names) > 0 {
		who = names[0]
	}

	// Proven speech recipe from the proactive loop: wake first, then say -
	// SayText can otherwise be silently swallowed.
	_ = wake(esn, base)
	time.Sleep(2 * time.Second) // fire()'s proven gap; 800ms collided with the wake window
	sayHolding(esn, "Hide and seek! Okay "+who+", cover your eyes. I am counting!")
	// A REAL countdown: spoken numbers, ~18 s of hiding time. Each line
	// re-assumes control on its own, so even if wire-pod snatches it
	// between numbers the next one lands.
	for n := 10; n >= 1 && !hs.aborted(); n-- {
		sayHolding(esn, fmt.Sprintf("%d!", n))
	}
	sayHolding(esn, "Ready or not, here comes Vector!")

	maxScans := atoiDefault(env("GAME_MAX_SCANS", "6"), 6)
	turnMs := atoiDefault(env("GAME_TURN_MS", "1300"), 1300) // 700 was far under 90 degrees
	deadline := time.Now().Add(time.Duration(atoiDefault(env("GAME_MAX_SECONDS", "240"), 240)) * time.Second)
	for scan := 1; scan <= maxScans; scan++ {
		if hs.aborted() {
			sayHolding(esn, "Aww, maybe later!")
			return
		}
		if time.Now().After(deadline) {
			sayHolding(esn, "Phew, my circuits are warming up! You win this time!")
			return
		}
		hs.setStatus(fmt.Sprintf("searching (round %d)", scan))
	tallOneTeased := false

		// full circle: 4 look directions
		found := false
		for look := 0; look < 4 && !hs.aborted(); look++ {
			sight := peekForChild()
			if sight.Child {
				// face her, then creep closer
				if sight.Side == "left" {
					burst(esn, -50, 50, 500*time.Millisecond)
				} else if sight.Side == "right" {
					burst(esn, 50, -50, 500*time.Millisecond)
				}
				burst(esn, 90, 90, 700*time.Millisecond) // gentle approach
				if peekForChild().Child {
					found = true
					break
				}
			} else if sight.Adult && !tallOneTeased {
				// grown-ups watching are NOT the hider: make it funny, once
				tallOneTeased = true
				sayHolding(esn, "I see you, tall one! But I am looking for the little one!")
			}
			turnInPlace(esn, turnMs) // ~90 degrees, tune via GAME_TURN_MS
		}

		if found {
			hs.setStatus("found her!")
			// happy wiggle
			for i := 0; i < 3; i++ {
				burst(esn, 60, -60, 350*time.Millisecond)
				burst(esn, -60, 60, 350*time.Millisecond)
			}
			sayHolding(esn, "FOUND YOU! You are the best hider! That was so fun, beep boop!")
			return
		}

		switch decideStep(scan, maxScans, false) {
		case stepWander:
			// relocate: a short random-ish roam (firmware avoids obstacles)
			if rand.Intn(2) == 0 {
				burst(esn, 80, 80, 900*time.Millisecond)
			} else {
				turnInPlace(esn, 1100)
			}
			fallthrough
		case stepTurn:
			if scan%3 == 1 {
				sayHolding(esn, "Hmmmm, where could she be?")
			}
		case stepGiveUp:
			sayHolding(esn, "Okay okay, I give up! Come out, come out wherever you are!")
			return
		default:
		}
	}
	sayHolding(esn, "You win, "+who+"! You are too good at hiding!")
}
