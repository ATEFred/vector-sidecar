// proactive.go: lets the robot START conversations.
//
// When the house has been quiet for a while (no LLM traffic proxied, no
// fires), during configured daytime hours, the sidecar:
//  1. asks the LLM for one short, warm question for "his" child, flavored
//     by the memory notebook,
//  2. has the robot speak it via wire-pod's dashboard API (/say_text),
//  3. after the sentence finishes, triggers the wake button
//     (/button_hey_vector) so the mic is open and the child can just
//     answer - which then flows through the normal pipeline (memory +
//     conversation mode + newVoiceRequest chaining).
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

type proactive struct {
	enabled   bool
	windowLo  int // minutes from midnight
	windowHi  int
	idleGap   time.Duration // quiet time before he may speak up
	minGap    time.Duration // min time between two proactive questions
	maxPerDay int

	mu       sync.Mutex
	lastFire time.Time
	lastAsk  time.Time // last conversation seen through the proxy
	lastWhy  string    // last suppress reason (logged on change)
	dayKey   string
	dayCount int
	// unanswered counts fires that got no real reply: the gap doubles
	// (up to 4x) so a robot nobody answers does not become a parrot.
	unanswered int
}

var proClient = &http.Client{Timeout: 15 * time.Second}

var pro = &proactive{}

var reProTag = regexp.MustCompile(`[{}|]+`)

func (p *proactive) Configure() {
	p.enabled = env("PROACTIVE", "false") == "true"
	p.windowLo, p.windowHi = parseWindow(env("PROACTIVE_WINDOW", "09:00-20:00"))
	p.idleGap = parseDur(env("PROACTIVE_IDLE", "30m"))
	p.minGap = parseDur(env("PROACTIVE_MIN_GAP", "40m"))
	p.maxPerDay = atoiDefault(env("PROACTIVE_MAX_PER_DAY", "8"), 8)
}

// NoteSeen records that a conversation just happened (called per request).
func (p *proactive) NoteSeen() {
	p.mu.Lock()
	p.lastAsk = time.Now()
	p.mu.Unlock()
}

// noteAnswered records REAL words from the child (chain gate): any
// unanswered-fire backoff resets the moment she actually talks.
func (p *proactive) noteAnswered() {
	p.mu.Lock()
	p.unanswered = 0
	p.mu.Unlock()
}

// effectiveGap doubles per unanswered question, capped at 4x: he asks
// again sooner when he gets an answer, much later when nobody is there.
func effectiveGap(minGap time.Duration, unanswered int) time.Duration {
	if unanswered > 2 {
		unanswered = 2
	}
	return minGap << unanswered
}

// Status summarizes the scheduler for the admin console.
func (p *proactive) Status() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	win := fmt.Sprintf("%02d:%02d-%02d:%02d", p.windowLo/60, p.windowLo%60, p.windowHi/60, p.windowHi%60)
	st := map[string]any{
		"enabled": p.enabled, "window": win,
		"max_per_day": p.maxPerDay, "day_count": p.dayCount,
		"idle_after": p.idleGap.String(), "min_gap": p.minGap.String(),
	}
	if !p.lastFire.IsZero() {
		st["last_fire"] = p.lastFire
	}
	return st
}

// decide is pure so it can be unit-tested.
func decide(now time.Time, enabled bool, lo, hi int, idleGap, minGap time.Duration,
	maxPerDay int, lastAsk, lastFire time.Time, dayCount int) (bool, string) {
	if !enabled {
		return false, "disabled"
	}
	mins := now.Hour()*60 + now.Minute()
	if mins < lo || mins > hi {
		return false, "outside time window"
	}
	if now.Sub(lastAsk) < idleGap {
		return false, "child active recently"
	}
	if now.Sub(lastFire) < minGap {
		return false, "fired too recently"
	}
	if dayCount >= maxPerDay {
		return false, "daily cap reached"
	}
	return true, ""
}

func (p *proactive) Run() {
	// random phase so he doesn't always speak on the wall-clock round minute
	time.Sleep(time.Duration(rand.Intn(300)) * time.Second)
	tick := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	for range tick.C {
		now := time.Now()
		p.mu.Lock()
		dayKey := now.Format("2006-01-02")
		if dayKey != p.dayKey {
			p.dayKey, p.dayCount = dayKey, 0
		}
		ok, why := decide(now, p.enabled, p.windowLo, p.windowHi, p.idleGap,
			effectiveGap(p.minGap, p.unanswered),
			p.maxPerDay, p.lastAsk, p.lastFire, p.dayCount)
		if ok {
			p.lastFire = now
			p.dayCount++
			p.unanswered++
		}
		// visibility: log whenever the suppress reason changes (quiet otherwise)
		if !ok && why != p.lastWhy {
			log.Printf("proactive: waiting (%s)", why)
		}
		p.lastWhy = why
		p.mu.Unlock()
		if !ok {
			continue
		}
		if err := p.fire(); err != nil {
			log.Printf("proactive: skipped (%v)", err)
		} else {
			log.Printf("proactive: asked her something unprompted")
		}
	}
}

// Fire generates a question and makes the robot ask it, then opens his ears.
func (p *proactive) Fire() error { return p.fire() }

// activeESN returns the first active robot's ESN (wire-pod SDK routes all
// require ?serial=<esn>), cached briefly so re-activations recover fast.
func activeESN() (string, error) {
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	resp, err := proClient.Get(base + "/api-sdk/get_active_bots")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	var bots []struct {
		ESN    string `json:"esn"`
		Active bool   `json:"active"`
	}
	if json.Unmarshal(b, &bots) != nil {
		return "", fmt.Errorf("bad get_active_bots response")
	}
	for _, bot := range bots {
		if bot.Active && bot.ESN != "" {
			return bot.ESN, nil
		}
	}
	return "", fmt.Errorf("no active robot")
}

func (p *proactive) fire() error {
	if faceBusy() {
		return fmt.Errorf("face learning in progress - parked")
	}
	esn, err := activeESN()
	if err != nil {
		return err
	}
	q, err := generateQuestion()
	if err != nil {
		return err
	}
	base := env("WIREPOD_URL", "http://wire-pod:8080")

	// 2.0.1 only renders SDK speech while a client holds behavior control
	// (proven live with voice_test2.sh). Take it, speak, give it back.
	if err := behaviorControl(esn, base); err != nil {
		return err
	}
	spoken := false
	defer func() {
		if !spoken {
			releaseControl(esn, base)
		}
	}()

	// Wake him so he turns toward her before the question.
	if err := wake(esn, base); err != nil {
		return err
	}
	time.Sleep(2 * time.Second) // wake animation settles

	sayURL := base + "/api-sdk/say_text?serial=" + url.QueryEscape(esn) + "&text=" + url.QueryEscape(q)
	resp, err := proClient.Get(sayURL)
	if err != nil {
		return fmt.Errorf("say_text unreachable: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	if strings.Contains(strings.ToLower(string(body)), "error") {
		return fmt.Errorf("say_text: %s", strings.TrimSpace(string(body)))
	}
	// let the sentence finish playing before touching his state again
	time.Sleep(speechDuration(q))
	chain.spoke(q) // his question echoing back must not count as "she answered"

	releaseControl(esn, base)
	spoken = true

	// Now press his button so she can just answer - no "hey Vector".
	if err := wake(esn, base); err != nil {
		log.Printf("proactive: spoke but ears stayed closed: %v", err)
	}
	log.Printf("proactive question asked: %q", q)
	return nil
}

// behaviorControl grabs SDK authority (needed for SayText on 2.0.1).
func behaviorControl(esn, base string) error {
	resp, err := proClient.Get(base + "/api-sdk/assume_behavior_control?serial=" + url.QueryEscape(esn) + "&priority=1")
	if err != nil {
		return fmt.Errorf("behavior control unreachable: %w", err)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	if strings.Contains(strings.ToLower(string(b)), "error") {
		return fmt.Errorf("assume_behavior_control: %s", strings.TrimSpace(string(b)))
	}
	return nil
}

// releaseControl hands SDK authority back to his normal brain.
func releaseControl(esn, base string) {
	resp, err := proClient.Get(base + "/api-sdk/release_behavior_control?serial=" + url.QueryEscape(esn))
	if err != nil {
		return
	}
	resp.Body.Close()
}

// wake presses Vector's button (wakes him, or opens his ears for ~8s).
func wake(esn, base string) error {
	resp, err := proClient.Get(base + "/api-sdk/trigger_wake_word?serial=" + url.QueryEscape(esn))
	if err != nil {
		return fmt.Errorf("wake unreachable: %w", err)
	}
	wbody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	if strings.Contains(strings.ToLower(string(wbody)), "error") {
		return fmt.Errorf("wake: %s", strings.TrimSpace(string(wbody)))
	}
	return nil
}

// speechDuration estimates how long SayText takes (DurationScalar 1.0).
func speechDuration(text string) time.Duration {
	d := 1500*time.Millisecond + time.Duration(len([]rune(text)))*120*time.Millisecond
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func generateQuestion() (string, error) {
	names := mem.Names()
	who := "the little girl you live with, your best friend"
	if len(names) > 0 {
		who = names[0] + ", the little girl you live with, your best friend"
	}
	sys := "You are Vector, a tiny cute home robot toy. You adore " + who +
		". You speak in short, simple, playful sentences a 6 year old understands."
	userPrompt := "You miss her and want to start a conversation. Based on your memory notebook, " +
		"ask ONE short warm question (max 14 words) about her, her interests, or something you two talked about. " +
		"If you have no memories yet, ask something curious about her day or a silly either-or question. " +
		"Output ONLY the question, no quotes, no commands."
	mb := mem.Block()
	if mb != "" {
		sys += mb
	}
	body := map[string]any{
		"model":                env("MODEL", "Qwen3.8 Flash Next"),
		"max_tokens":           60,
		"temperature":          0.9,
		"stream":               false,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
		"messages": []map[string]string{
			{"role": "system", "content": sys},
			{"role": "user", "content": userPrompt},
		},
	}
	bb, _ := json.Marshal(body)
	up := strings.TrimRight(env("UPSTREAM", "http://llm-server:8080"), "/") + "/v1/chat/completions"
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Post(up, "application/json", bytes.NewReader(bb))
	if err != nil {
		return "", err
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
		return "", errBadUpstream
	}
	q := stripTags(out.Choices[0].Message.Content)
	q = reProTag.ReplaceAllString(q, "")
	q = strings.Trim(strings.TrimSpace(q), "\"'")
	if q == "" {
		return "", errBadUpstream
	}
	if len([]rune(q)) > 140 {
		q = string([]rune(q)[:140])
	}
	return q, nil
}

func parseWindow(s string) (int, int) {
	lo, hi := 9*60, 20*60
	var h1, m1, h2, m2 int
	if _, err := fmt.Sscanf(s, "%d:%d-%d:%d", &h1, &m1, &h2, &m2); err == nil {
		lo, hi = h1*60+m1, h2*60+m2
	}
	return lo, hi
}

func parseDur(s string) time.Duration {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 30 * time.Minute
	}
	return d
}

func atoiDefault(s string, def int) int {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil || n <= 0 {
		return def
	}
	return n
}
