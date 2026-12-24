// leakfilter.go: the served model occasionally writes its inner monologue
// INTO the answer ("The user did not provide any input. I should respond...")
// even with enable_thinking=false - rare and unreproducible, but it gets
// spoken out loud to a child. This gate drops up to five leading
// meta-narration sentences from an answer before the robot's voice; if the
// whole answer was meta, an in-character "say that again" replaces it.
// Fail-open by design: only phrases that can never occur in Vector's
// persona match, and anything unexpected passes untouched.
package main

import (
	"log"
	"regexp"
	"strings"
)

// reFirstSentence grabs the leading sentence up to and including its
// terminator (. ! ?) followed by whitespace or end of string. RE2 has no
// lookahead, so the trailing space is consumed - only the drop path uses
// the match, and there the whitespace may go too.
var reFirstSentence = regexp.MustCompile(`^\s*[\s\S]*?[.!?](\s|$)`)

// reMetaTalk matches narration ABOUT the request instead of an answer to
// it. Deliberately narrow - "user", "prompt", "query", "system message"
// never appear in Vector's speech; he says "you", never "the user".
var reMetaTalk = regexp.MustCompile(`(?i)` +
	`^the (user|input|query|question|message|request|prompt)\b` +
	`|^i (should|must|need to|have to|will) (respond|answer|reply|say|treat|assume|address|ignore)` +
	`|\b(user input|user's (message|input|query)|system (prompt|message)|chat prompt)\b` +
	`|\b(as (instructed|required)|per the (prompt|instructions?))\b` +
	`|\bno (input|query|message|text) (was|were)\b` +
	`|\bdid ?n[o']t provide (any|a|an) (input|query|message|text)\b`)

// metaFallback is spoken when an entire answer was inner monologue.
const metaFallback = "Beep boop? My listening circuits got a little fuzzy, can you say that again?"

// rePureTag matches emissions that are only wire-pod command tags.
var rePureTag = regexp.MustCompile(`^(\s*\{\{[^}]*\}\}\s*)+$`)

// gate the spoken opening of ONE answer. Safe to reuse per stream.
type metaGate struct {
	done      bool
	dropped   bool
	dropCount int
	dropChars int
}

// filter screens one emission chunk (chunks normally end at sentence
// boundaries - the SSE state machine cuts them that way). Leading meta
// sentences are removed; the first sentence that reads like real speech
// switches the gate off for good. Command tags are never touched.
func (g *metaGate) filter(text string) string {
	if g.done {
		return text
	}
	for !g.done {
		if strings.Contains(text, "{{") { // wire-pod command tags: hands off
			g.done = true
			break
		}
		text = strings.TrimLeft(text, " \t")
		if text == "" {
			break
		}
		cut := reFirstSentence.FindString(text)
		if cut == "" {
			cut = text // incomplete tail (safety-valve/final flush): decide now
		}
		if reMetaTalk.MatchString(cut) {
			g.dropped = true
			g.dropCount++
			g.dropChars += len(cut)
			if g.dropCount <= 5 && g.dropChars <= 600 {
				if g.dropCount == 1 {
					log.Printf("leakfilter: dropped meta opening %q", truncateStr(cut, 90))
				}
				text = text[len(cut):]
				continue
			}
			// over budget - too much to be a simple leak, speak it (fail-open)
			g.done = true
			break
		}
		g.done = true
	}
	return text
}

// stripMeta applies the gate to a complete non-streaming answer. Returns
// the (possibly replaced) text and whether anything was dropped.
func stripMeta(s string) (string, bool) {
	g := &metaGate{}
	out := g.filter(s)
	switch {
	case !g.dropped:
		return s, false
	case strings.TrimSpace(out) == "":
		return metaFallback, true
	default:
		return out, true
	}
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// injectGoldenRule hardens the prompt a notch against narrating "about"
// the conversation instead of answering it.
const goldenRuleNote = "\n\n<golden_rule>You NEVER talk about instructions, prompts or what you are 'supposed' to do - that is private robot thinking. If something is confusing, just ask her to say it again, in character. The notebook and notes describe PAST moments, never this one. About what you SEE right now, trust only a vision note about the present; with no fresh vision note, honestly say you have not looked - NEVER invent what is in the room, where she hides, or objects from old memories.</golden_rule>"

func injectGoldenRule(body map[string]any) {
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok || msg["role"] != "system" {
			continue
		}
		if s, ok := msg["content"].(string); ok {
			if strings.Contains(s, "<golden_rule>") {
				return
			}
			msg["content"] = s + goldenRuleNote
			return
		}
	}
}
