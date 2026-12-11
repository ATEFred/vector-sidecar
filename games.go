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
	"sync"
	"time"
)

type hideSeek struct {
	mu      sync.Mutex
	running bool
	abort   chan struct{}
	status  string
}

var hs = &hideSeek{}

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

const hidePrompt = `Vector plays hide-and-seek; this is his low floor camera.
Answer ONLY this JSON: {"visible":true|false,"side":"left|center|right"}
visible=true only if a real child is visible. If no child, side=center.`

type hideSight struct {
	Visible bool   `json:"visible"`
	Side    string `json:"side"`
}

func peekForChild() hideSight {
	frame, err := vis.peekFrame()
	if err != nil {
		return hideSight{}
	}
	txt, err := vis.askVLM(frame, hidePrompt)
	if err != nil {
		return hideSight{}
	}
	var s hideSight
	if m := reBrace.FindString(txt); m != "" {
		_ = json.Unmarshal([]byte(m), &s)
	}
	return s
}

// sayHolding speaks while the caller already holds behavior control.
func sayHolding(esn, text string) {
	base := env("WIREPOD_URL", "http://wire-pod:8080")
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
		return
	}

	names := mem.Names()
	who := "my friend"
	if len(names) > 0 {
		who = names[0]
	}

	sayHolding(esn, "Hide and seek! Okay "+who+", cover your eyes. I am counting!")
	// counting window so she can hide
	for i := 1; i <= 5 && !hs.aborted(); i++ {
		time.Sleep(3 * time.Second)
	}
	sayHolding(esn, "Ready or not, here comes Vector!")

	maxScans := atoiDefault(env("GAME_MAX_SCANS", "6"), 6)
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

		// full circle: 4 look directions
		found := false
		for look := 0; look < 4 && !hs.aborted(); look++ {
			sight := peekForChild()
			if sight.Visible {
				// face her, then creep closer
				if sight.Side == "left" {
					burst(esn, -50, 50, 500*time.Millisecond)
				} else if sight.Side == "right" {
					burst(esn, 50, -50, 500*time.Millisecond)
				}
				burst(esn, 90, 90, 700*time.Millisecond) // gentle approach
				if peekForChild().Visible {
					found = true
					break
				}
			}
			turnInPlace(esn, 700) // ~90 degrees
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
