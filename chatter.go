// chatter.go: stops the robot from holding a conversation with the room.
//
// FORCE_CONVERSATION keeps the mic hot after every answer - that is how a
// natural back-and-forth flows - but it is also an amplifier. Live on
// Christmas morning: an echo of his own voice or a stray "huh" restarted a
// turn, the model politely answered and re-armed, forever. He "kept asking
// questions non stop and never shut up", and while that chain ran the
// wake word could not get a slot.
//
// Rule: the mic stays open on REAL WORDS only. A turn whose user text is
// empty, a filler sound ("uh", "hmm"), or an echo of what he himself just
// said counts as WEAK. After CONV_DRIFT_MAX (default 2) consecutive weak
// turns the sidecar strips every newVoiceRequest re-arm from the answer:
// the exchange dies on the spot and the wake word works again. One real
// word from the child resets the counter and the chain flows normally.
package main

import (
	"log"
	"strings"
	"sync"
	"unicode"
)

type chainGate struct {
	mu    sync.Mutex
	weak  int             // consecutive turns without real words from the child
	heard map[string]bool // lowercase words HE spoke recently (echo detector)
}

var chain = &chainGate{heard: map[string]bool{}}

// fillerWords are hesitation sounds a speech recogniser happily transcribes
// out of thin air. Laughter ("haha") is deliberately NOT filler: it means
// somebody is engaged.
var fillerWords = map[string]bool{
	"uh": true, "uhh": true, "uhhh": true, "um": true, "umm": true, "ummm": true,
	"hmm": true, "hmmm": true, "hm": true, "hmph": true, "mhm": true, "mhmm": true,
	"mm": true, "mmm": true, "oh": true, "ohh": true, "eh": true, "ehh": true,
	"ah": true, "ahh": true, "huh": true, "huhh": true, "uhuh": true, "ahem": true,
	"err": true, "erm": true,
}

func normalizeWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// substantive: at least one real word - non-filler, and at least two
// characters (single stray letters are recogniser noise; "go", "no",
// "si" still count, so a child answering "yes" or "cake" is present).
func substantive(s string) bool {
	for _, t := range normalizeWords(s) {
		if fillerWords[t] {
			continue
		}
		if len([]rune(t)) >= 2 {
			return true
		}
		for _, r := range t {
			if unicode.IsDigit(r) {
				return true
			}
		}
	}
	return false
}

// echoTurn: did the "user" just parrot the robot? His mic hears his own
// speaker, and one full question coming back as an "answer" is the loop
// signature. >=3 words with >=80% of them already in his recent speech is
// an echo; short genuine replies ("yes cake!") pass.
func (g *chainGate) echoTurn(userText string) bool {
	toks := normalizeWords(userText)
	if len(toks) < 3 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	hits := 0
	for _, t := range toks {
		if g.heard[t] {
			hits++
		}
	}
	return hits*5 >= len(toks)*4
}

// note records one NON-SILENT conversation turn. Pure silence never
// reaches here as a turn: wire-pod's empty-text requests are closed by the
// no-audio gate before the model sees them, so counting them again would
// punish normal wake-word traffic. What DOES count: filler ("uh", "hmm")
// and echoes of his own voice - the fuel of the self-sustaining loop.
func (g *chainGate) note(userText string) {
	if strings.TrimSpace(userText) == "" {
		return
	}
	real := substantive(userText) && !g.echoTurn(userText)
	g.mu.Lock()
	defer g.mu.Unlock()
	if real {
		if g.weak > 0 {
			log.Printf("chatter: real words again - chain reopened")
		}
		g.weak = 0
		pro.noteAnswered()
		return
	}
	g.weak++
	if g.weak == chainDriftMax() {
		log.Printf("chatter: %d weak turns in a row - next answer leaves the mic closed", g.weak)
	}
}

// spoke records what the robot just said. Only the LATEST utterance is
// kept: an echo is his own voice bouncing back immediately, not a word
// Maya reuses ten minutes later.
func (g *chainGate) spoke(text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.heard = map[string]bool{}
	for _, t := range normalizeWords(text) {
		g.heard[t] = true
	}
}

// mayReArm reports whether the chain is healthy enough to keep the
// microphone open after the next answer.
func (g *chainGate) mayReArm() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.weak < chainDriftMax()
}

func chainDriftMax() int { return atoiDefault(env("CONV_DRIFT_MAX", "2"), 2) }
