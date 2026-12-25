package main

import "testing"

func TestMatchAction(t *testing.T) {
	hits := map[string]string{
		"go explore":                           "explore",
		"explore the room":                     "explore",
		"go and explore around":                "explore",
		"hey vector can you please go explore": "explore",
		"that go explore":                      "explore", // transcribed noise lead
		"and dance":                            "dance",
		"esplora":                              "explore",
		"fai un giro":                          "explore",
		"lift your arms":                       "arms",
		"raise your arm":                       "arms",
		"show me your arms":                    "arms",
		"can you lift your arms up":            "arms",
		"alza le braccia":                      "arms",
		"arms up":                              "arms",
		"lift up your arms":                    "arms",
		"put your arms up":                     "arms",
		"vector raise your arms":               "arms",
		"dance":                                "dance",
		"vector, dance":                        "dance",
		"let's dance":                          "dance",
		"balla":                                "dance",
		"spin around":                          "spin",
		"twirl":                                "spin",
		"turn around":                          "spin",
		"look up":                              "look_up",
		"please look down":                     "look_down",
		"shake your head":                      "shake_head",
		"nod":                                  "nod",
		"come here":                            "come_here",
		"vieni qui":                            "come_here",
	}
	misses := []string{
		"tell me about space exploration",
		"what is an arm",
		"do cats dream",
		"how do I stop being scared",
		"i looked up dinosaur facts",
		"come here often? no thanks",
		"what did you explore today", // past tense chat: not a command
		"stop",                       // stop is only a stop WHILE busy (separate regex)
		"hey vector",
	}
	for phrase, want := range hits {
		a := matchAction(phrase)
		if a == nil {
			t.Errorf("matchAction(%q) = nil, want %s", phrase, want)
			continue
		}
		if a.ID != want {
			t.Errorf("matchAction(%q) = %s, want %s", phrase, a.ID, want)
		}
	}
	for _, phrase := range misses {
		if a := matchAction(phrase); a != nil {
			t.Errorf("matchAction(%q) = %s, want nil", phrase, a.ID)
		}
	}
}

func TestActionStopRegex(t *testing.T) {
	hits := []string{"stop", "stop it", "stop dancing", "basta", "fermo", "that's enough"}
	misses := []string{"stop playing the game", "don't stop believing", "tasto"}
	for _, s := range hits {
		if !reActionStop.MatchString(s) {
			t.Errorf("reActionStop should match %q", s)
		}
	}
	for _, s := range misses {
		if reActionStop.MatchString(s) {
			t.Errorf("reActionStop should NOT match %q", s)
		}
	}
}
