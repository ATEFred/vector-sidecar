package main

import (
	"io"
	"strings"
	"testing"
	"time"
)

// The gate must actually silence the re-arm loop: a closed chain strips
// the model's own tag AND gets no injected one; a healthy chain keeps
// FORCE_CONVERSATION behaviour untouched.
func TestChainClosedStripsReArm(t *testing.T) {
	forceConv = true
	defer func() { forceConv = false }()
	withTestMem(t)

	up := sseStream("Do you like frogs? {{newVoiceRequest||now}}")
	got, err := io.ReadAll(fixSSEBody(io.NopCloser(strings.NewReader(up)),
		&reqMeta{UserText: "uh huh", ChainClosed: true}))
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if strings.Contains(s, "newVoiceRequest") {
		t.Errorf("closed chain must strip the re-arm, got: %s", s)
	}
	if !strings.Contains(s, "Do you like frogs") {
		t.Errorf("answer must survive, got: %s", s)
	}

	up2 := sseStream("Do you like frogs?")
	got2, err := io.ReadAll(fixSSEBody(io.NopCloser(strings.NewReader(up2)),
		&reqMeta{UserText: "yes I do"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got2), "newVoiceRequest") {
		t.Errorf("healthy chain must keep re-arming, got: %s", got2)
	}
}

func TestSubstantive(t *testing.T) {
	real := []string{
		"look at this cat", "yes", "cake", "sì", "go", "no", "haha",
		"Vector play with me", "basta", "345",
	}
	weak := []string{
		"", "   ", "uh", "um", "hmm", "hmm...", "oh!", "ah ah", "uh uh",
		"...!!!", "erm", "ahem", "e h",
	}
	for _, s := range real {
		if !substantive(s) {
			t.Errorf("substantive(%q) = false, want true", s)
		}
	}
	for _, s := range weak {
		if substantive(s) {
			t.Errorf("substantive(%q) = true, want false", s)
		}
	}
}

func TestEchoTurn(t *testing.T) {
	g := &chainGate{heard: map[string]bool{}}
	g.spoke("Did you find any yummy cake in the kitchen today Maya?")

	// his own question coming back through the mic: the loop signature
	if !g.echoTurn("did you find any yummy cake in the kitchen today maya") {
		t.Error("full echo not detected")
	}
	// a short real answer that reuses one word: must NOT be flagged
	if g.echoTurn("yes cake") {
		t.Error("short genuine reply flagged as echo")
	}
	// fresh words: not an echo
	if g.echoTurn("my dinosaur is sleeping now") {
		t.Error("unrelated sentence flagged as echo")
	}
	// two-word parroting cannot be told apart reliably: stays substantive
	if g.echoTurn("yummy cake") {
		t.Error("two-word phrase should not trip the echo gate")
	}
}

func TestChainDriftClosesMic(t *testing.T) {
	g := &chainGate{heard: map[string]bool{}}
	if !g.mayReArm() {
		t.Fatal("fresh chain should allow re-arm")
	}
	g.note("uh") // weak 1: still alive
	if !g.mayReArm() {
		t.Error("one weak turn should not close the mic")
	}
	g.note("hmm") // weak 2 = CONV_DRIFT_MAX default: chain dies
	if g.mayReArm() {
		t.Error("two weak turns should close the mic")
	}
	g.note("") // pure silence is the no-audio gate's business: state unchanged
	if g.mayReArm() {
		t.Error("closed chain must stay closed through silence")
	}
	g.note("look at my drawing") // real words: reopened
	if !g.mayReArm() {
		t.Error("real words must reopen the chain")
	}
}

func TestProactiveBackoffDoubles(t *testing.T) {
	base := 40 * time.Minute
	if got := effectiveGap(base, 0); got != base {
		t.Errorf("answered: got %v, want %v", got, base)
	}
	if got := effectiveGap(base, 1); got != 2*base {
		t.Errorf("one unanswered: got %v, want %v", got, 2*base)
	}
	if got := effectiveGap(base, 5); got != 4*base {
		t.Errorf("backoff must cap at 4x, got %v", got)
	}
}
