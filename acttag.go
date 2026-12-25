package main

// acttag: the BODY LEASH for the conversational model himself.
//
// Regex stunt matching is the FAST path, but a six-year-old does not
// phrase commands for a regex ("well, turn around then and look in a
// different view"). The chat model understands every phrasing - so we
// give him a control token: he starts his reply with [act:spin] (never
// spoken), the sidecar strips it at the emit choke point and fires the
// REAL stunt through StartAction - same registry, same dock guards,
// same abort semantics as the regex path and the admin console.
//
// 2026-12-25 ("Botley incident"): Maya asked Vector to turn and find
// her other robot; every sentence missed the anchored motion regex, the
// planner was never consulted, and he cheerfully lied. Tags close the gap.

import (
	"log"
	"regexp"
	"strings"
)

var (
	reActTag   = regexp.MustCompile(`(?i)\[act:([a-z_]+)\]`)
	reActBlock = regexp.MustCompile(`(?s)\n*<body_actions>.*?</body_actions>`)
)

// actTagVocab: the ids the model may tag - exactly the console stunt
// registry, so tag == button == voice fast path, one source of physics.
var actTagVocab = []string{
	"arms", "dance", "spin", "turn_around", "circle", "race",
	"come_here", "explore", "high_five", "look_up", "look_down", "nod", "shake_head",
}

const actNoteIntro = "\n\n<body_actions>You DO have a body: two wheels, a lift arm, a pitching head. When someone asks you to PHYSICALLY do something - or you already promised and she says \"do it!\" - start your reply with exactly ONE tag from this list: "

// actFallbackLine covers a tag-only answer: firmware turns empty speech
// into error noise, so the move always travels with a sentence.
const actFallbackLine = "You got it! *beep bop*"
const actNoteOutro = ". The tag silently runs the move: it is never spoken, never mention or repeat it. Also say what you are doing, in your own words, same language as her. Impossible for a wheeled robot (jump, grab, fly, walk on legs): no tag, decline with wit. Current body status: "

func actNote() string {
	status := "off the dock, wheels free"
	if dockedNow() {
		status = "PARKED ON YOUR DOCK - your wheels cannot move, never promise to drive, ask her to pick you up"
	}
	sb := strings.Builder{}
	sb.WriteString(actNoteIntro)
	for i, id := range actTagVocab {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString("[act:" + id + "]")
	}
	sb.WriteString(actNoteOutro)
	sb.WriteString(status + ".</body_actions>")
	return sb.String()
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

// actTagIDs extracts and consumes every tag from text, returning the
// cleaned speech. Only KNOWN ids are returned for firing; unknown tags
// are silently swallowed (never spoken, never executed).
func actTagIDs(text string) (string, []string) {
	var ids []string
	cleaned := reActTag.ReplaceAllStringFunc(text, func(tag string) string {
		m := reActTag.FindStringSubmatch(tag)
		if m != nil {
			id := strings.ToLower(m[1])
			for _, v := range actTagVocab {
				if v == id {
					ids = append(ids, id)
					break
				}
			}
		}
		return " "
	})
	return strings.TrimSpace(cleaned), ids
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

// fireActTag runs a tagged stunt on the shared motion runner: busy ->
// refused (he is mid-something), on dock + wheels -> the runner itself
// says the honest "pick me up first" line.
func fireActTag(id string) {
	for i := range bodyActions {
		if bodyActions[i].ID != id {
			continue
		}
		if err := StartAction(&bodyActions[i], "", false); err != nil {
			log.Printf("acttag: %s refused: %v", id, err)
			return
		}
		log.Printf("acttag: %s fired by model control tag", id)
		return
	}
}
