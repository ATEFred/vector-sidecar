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
		"turn":                                 "spin",
		"look up":                              "look_up",
		"please look down":                     "look_down",
		"shake your head":                      "shake_head",
		"nod":                                  "nod",
		"come here":                            "come_here",
		"vieni qui":                            "come_here",
		"high five":                            "high_five",
		"highfive":                             "high_five",
		"high-five":                            "high_five",
		"give me five":                         "high_five",
		"give me a high five":                  "high_five",
		"can you high five me":                 "high_five",
		"hey vector high five":                 "high_five",
		"dammi il cinque":                      "high_five",
		"dai il cinque":                        "high_five",
		"fammi un cinque":                      "high_five",
		"batti il cinque":                      "high_five",
		"drive in a circle":                    "circle",
		"can you do a big circle":              "circle",
		"circle around":                        "circle",
		"hey vector go in a circle":            "circle",
		"fai un cerchio":                       "circle",
		"girella":                              "circle",
		"vai in cerchio":                       "circle",
		"race":                                 "race",
		"let's race":                           "race",
		"race you":                             "race",
		"race with my other robot":             "race",
		"can we race":                          "race",
		"ready set go":                         "race",
		"vroom vroom":                          "race",
		"fai la corsa":                         "race",
		"partenza":                             "race",
		"turn around":                          "turn_around",
		"vector turn around":                   "turn_around",
		"please turn yourself around":          "turn_around",
		"do a u-turn":                          "turn_around",
		"voltati":                              "turn_around",
		"girati su te stesso":                  "turn_around",
	}
	misses := []string{
		"tell me about space exploration",
		"what is an arm",
		"what is a high five",
		"how do you high five",
		"my hand hurts high five",
		"do cats dream",
		"how do I stop being scared",
		"i looked up dinosaur facts",
		"come here often? no thanks",
		"what did you explore today", // past tense chat: not a command
		"stop",                       // stop is only a stop WHILE busy (separate regex)
		"hey vector",
		"race cars are fast", // chatter about racing, not a start gun
		"what is a circle",
		"the earth goes in a circle around the sun",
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

// Whisper writes what it hears: trailing addressees ("victor"), commas and
// question marks. The live bug: "can you dance, victor?" sailed past every
// stunt regex and the model rambled about not having feet.
func TestVocativeTails(t *testing.T) {
	cases := map[string]string{
		"can you dance, victor?":     "dance",
		"dance!":                     "dance",
		"hey victor can you dance":   "dance",
		"go explore, vector.":        "explore",
		"spin around please":         "spin",
		"come here, victor please!":  "come_here",
		"stop it, vector":            "stop",
		"victor, lift your arms up?": "arms",
	}
	for phrase, want := range cases {
		norm := commandText(phrase)
		if want == "stop" {
			if !reActionStop.MatchString(norm) {
				t.Errorf("reActionStop should match %q (norm %q)", phrase, norm)
			}
			continue
		}
		a := matchAction(norm)
		if a == nil || a.ID != want {
			t.Errorf("%q -> norm %q -> %+v, want %s", phrase, norm, a, want)
		}
	}
	// Prose must stay prose even after tail-stripping.
	for _, s := range []string{"how old are you?", "tell me about your day, vector please"} {
		if a := matchAction(commandText(s)); a != nil {
			t.Errorf("prose %q must not match stunt %s", s, a.ID)
		}
	}
}
