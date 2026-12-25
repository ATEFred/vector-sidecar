// memory.go: persistent "notebook about the child" for the robot.
//
// Every proxied conversation is appended to MEMORY_DIR/history.jsonl.
// After a few exchanges a background job asks the LLM to fold the raw
// transcript into a STRUCTURED notebook (profile.json) with sections that
// have different lifetimes: identity is sticky, "right now" rolls, stories
// are dated and append-only. The whole notebook is injected into every
// future system prompt so the robot knows his best friend across restarts.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var mem = &Memory{dir: env("MEMORY_DIR", "/memory")}

// section defnes one notebook shelf: key, human label, hard cap.
type section struct {
	Key   string
	Label string
	Cap   int
}

var sections = []section{
	{"core", "who she is (name, age, family, home)", 20},
	{"loves", "things she loves", 25},
	{"wary", "things she does not like or is scared of (keep nuance like 'used to be scared, now okay')", 12},
	{"people", "her people and pets (names, who they are)", 15},
	{"life", "her life RIGHT NOW (school, routines, what she is into this month; replace things that are no longer true)", 20},
	{"stories", "dated memories and milestones, newest first, keep the date like 'Dec 2026:'", 15},
	{"us", "inside jokes between Vector and her, promises, anything she said 'remember that...', and things SHE TAUGHT Vector (he is the student, she is the teacher)", 15},
}

type notebook struct {
	Sections map[string][]string
}

func newNotebook() notebook { return notebook{Sections: map[string][]string{}} }

func (nb notebook) total() int {
	n := 0
	for _, s := range sections {
		n += len(nb.Sections[s.Key])
	}
	return n
}

func (nb notebook) text() string {
	var sb strings.Builder
	for _, s := range sections {
		sb.WriteString("[" + s.Key + "]\n")
		for _, f := range nb.Sections[s.Key] {
			sb.WriteString("- " + f + "\n")
		}
	}
	return sb.String()
}

// enforce applies the per-section caps (code-enforced, never trust the LLM).
func (nb notebook) enforce() notebook {
	out := newNotebook()
	for _, s := range sections {
		var keep []string
		for _, f := range nb.Sections[s.Key] {
			f = strings.TrimSpace(f)
			if f != "" && len(f) <= 200 {
				keep = append(keep, f)
			}
			if len(keep) >= s.Cap {
				break
			}
		}
		if len(keep) > 0 {
			out.Sections[s.Key] = keep
		}
	}
	return out
}

type Memory struct {
	mu           sync.Mutex
	dir          string
	nb           notebook
	pending      int
	lastConsol   time.Time
	names        []string // favorite human names from wire-pod face DB
	namesFetched time.Time
	consolQueue  chan bool
}

type exchange struct {
	T    time.Time `json:"t"`
	User string    `json:"user"`
	Bot  string    `json:"bot"`
}

var reTagStrip = regexp.MustCompile(`\{\{[^{}]*\}\}`)

// reqMeta carries per-request context from the Director to the response
// filter so finished exchanges can be recorded.
type reqMeta struct {
	UserText string
	// Close is true when the CHILD ended the conversation ("bye bye", "be
	// quiet"): the sidecar then strips/omits any mic re-arm so he can hush.
	Close bool
	// NoGetImage is true for "what do you see" questions that a silent
	// sidecar peek just answered: the theatrical {{getImage}} command
	// (3-2-1 countdown + shutter) is stripped from the reply.
	NoGetImage bool
	// ChainClosed is true when the chain gate (chatter.go) detected weak
	// turns (filler/echo) piling up: the answer then gets every mic
	// re-arm stripped so the loop dies and the wake word works again.
	// Zero value (false) = normal, re-arm allowed.
	ChainClosed bool
	// retryBody keeps the rewritten request so the stream can be silently
	// re-issued if upstream dies before the child hears a single word.
	retryBody []byte
}

// reUserStop detects the child trying to end or mute the conversation.
// Kept to unambiguous phrases so "tell me about quiet animals" stays safe.
var reUserStop = regexp.MustCompile(`(?i)\b(bye[-\s]?bye|goodbye|good\s?(night|bye)|see (ya|you)|that'?s all|no more|be quiet|shh+|shut up|stop talking|i'?m done|enough now|sleep well|talk later|farewell)\b`)

// reCloseQuestion marks "what does goodbye mean" style questions - those are
// NOT an intent to end, even though they contain a stop word.
var reCloseQuestion = regexp.MustCompile(`(?i)\b(what|whats|what's|how|does|mean|means|meaning|why)\b`)

// isCloseIntent is true when the child means to end/mute the conversation.
func isCloseIntent(text string) bool {
	if !reUserStop.MatchString(text) {
		return false
	}
	return !reCloseQuestion.MatchString(text)
}

// extractUserText returns the last user message (string or text parts).
func extractUserText(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, ok := msgs[i].(map[string]any)
		if !ok || msg["role"] != "user" {
			continue
		}
		switch c := msg["content"].(type) {
		case string:
			return c
		case []any:
			var sb strings.Builder
			for _, p := range c {
				if part, ok := p.(map[string]any); ok {
					if s, ok := part["text"].(string); ok {
						sb.WriteString(s)
					}
				}
			}
			return sb.String()
		}
	}
	return ""
}

// injectMemoryNote appends the memory notebook block to the system prompt.
// Idempotent: a <memory_notebook> block already present is never doubled.
func injectMemoryNote(body map[string]any) {
	blk := mem.Block()
	if blk == "" {
		return
	}
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok || msg["role"] != "system" {
			continue
		}
		if s, ok := msg["content"].(string); ok {
			if strings.Contains(s, "<memory_notebook>") {
				return
			}
			msg["content"] = s + blk
			return
		}
	}
}

// Snapshot exposes memory state for the /memories debug endpoint.
func (m *Memory) Snapshot() (names []string, profile map[string][]string, pending int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := map[string][]string{}
	for k, v := range m.nb.Sections {
		cp[k] = append([]string(nil), v...)
	}
	return append([]string(nil), m.names...), cp, m.pending
}

// stripTags removes {{...}} directives so the notebook only stores speech.
func stripTags(s string) string {
	s = reTagStrip.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, voiceRequestTag, "")
	return strings.TrimSpace(s)
}

func (m *Memory) Load() {
	m.consolQueue = make(chan bool, 1)
	m.nb = newNotebook()
	_ = os.MkdirAll(m.dir, 0o755)
	if b, err := os.ReadFile(filepath.Join(m.dir, "profile.json")); err == nil {
		var obj map[string][]string
		if json.Unmarshal(b, &obj) == nil && len(obj) > 0 {
			m.nb = notebook{Sections: obj}.enforce()
		} else {
			// legacy flat-array profile: migrate into "life"
			var arr []string
			if json.Unmarshal(b, &arr) == nil && len(arr) > 0 {
				nb := newNotebook()
				nb.Sections["life"] = arr
				m.nb = nb.enforce()
				m.saveProfileLocked()
				log.Printf("memory: migrated legacy profile (%d facts) into sections", len(arr))
			}
		}
	}
	m.lastConsol = time.Now() // don't consolidate after a single first chat
	go m.consolidationLoop()
}

func (m *Memory) saveProfileLocked() {
	b, err := json.MarshalIndent(m.nb.Sections, "", " ")
	if err != nil {
		return
	}
	tmp := filepath.Join(m.dir, "profile.json.tmp")
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(m.dir, "profile.json"))
	}
}

// Block renders the notebook + names for prompt injection. Empty when
// nothing is known yet.
func (m *Memory) Block() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.nb.total() == 0 && len(m.names) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\n<memory_notebook>\n")
	sb.WriteString("These are YOUR private notes about your favorite human. You know her deeply. Use these naturally, like an old friend - NEVER read the list aloud.\n")
	if len(m.names) > 0 {
		sb.WriteString("Your favorite humans you have seen: " + strings.Join(m.names, ", ") + "\n")
	}
	for _, s := range sections {
		fs := m.nb.Sections[s.Key]
		if len(fs) == 0 {
			continue
		}
		sb.WriteString("[" + s.Label + "]\n")
		for _, f := range fs {
			sb.WriteString("- " + f + "\n")
		}
	}
	sb.WriteString("</memory_notebook>")
	return sb.String()
}

// Names returns the (cached) favorite-human names from the robot's face DB.
func (m *Memory) Names() []string {
	m.mu.Lock()
	if time.Since(m.namesFetched) < 10*time.Minute {
		names := m.names
		m.mu.Unlock()
		return names
	}
	m.mu.Unlock()
	names := fetchFaces()
	m.mu.Lock()
	m.names, m.namesFetched = names, time.Now()
	m.mu.Unlock()
	return names
}

func fetchFaces() []string {
	url := env("WIREPOD_URL", "http://wire-pod:8080") + "/api-sdk/get_faces"
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	var faces []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(b, &faces) != nil {
		return nil
	}
	var out []string
	for _, f := range faces {
		n := strings.TrimSpace(f.Name)
		if n != "" && !strings.EqualFold(n, "unknown") && !strings.EqualFold(n, "nobody") {
			out = append(out, n)
		}
	}
	return out
}

// Record stores one finished exchange and schedules consolidation.
func (m *Memory) Record(userText, botText string) {
	userText, botText = strings.TrimSpace(userText), stripTags(botText)
	if userText == "" || botText == "" {
		return
	}
	m.mu.Lock()
	f, err := os.OpenFile(filepath.Join(m.dir, "history.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		b, _ := json.Marshal(exchange{T: time.Now(), User: userText, Bot: botText})
		f.Write(append(b, '\n'))
		f.Close()
	}
	m.pending++
	need := m.pending >= 4 || (m.pending > 0 && time.Since(m.lastConsol) > 20*time.Minute)
	m.mu.Unlock()
	if need {
		select {
		case m.consolQueue <- true:
		default:
		}
	}
}

func (m *Memory) consolidationLoop() {
	for range m.consolQueue {
		if err := m.consolidate(); err != nil {
			log.Printf("memory: consolidation failed: %v", err)
		}
	}
}

func (m *Memory) tailHistory(n int) []exchange {
	b, err := os.ReadFile(filepath.Join(m.dir, "history.jsonl"))
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	var out []exchange
	for _, l := range lines {
		var e exchange
		if json.Unmarshal([]byte(l), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

func consolSystem() string {
	var caps []string
	for _, s := range sections {
		caps = append(caps, s.Key+" ("+s.Label+"): max "+itoa(int64(s.Cap)))
	}
	return "You maintain Vector's memory notebook about the child he lives with. " +
		"Today is " + time.Now().Format("January 2, 2006") + ". " +
		`Update the notebook using ONLY what she said in the conversation. Never invent facts. ` +
		`KEEP (highest priority first): anything she says with 'remember that'; facts about who she is; ` +
		`family and pets; strong feelings (loves, hates, scared of, proud of); milestones and events ` +
		`(keep a rough date like 'Dec 2026:'); inside jokes and promises. ` +
		`DROP: one-off questions she asked (how big is the sun is NOT a fact about her), passing moods ` +
		`(I am sleepy now), duplicates. Merge near-duplicates into the single best phrasing. ` +
		`A 'core' fact may only change when the conversation contradicts it - otherwise keep it forever. ` +
		`'life' should say what is true NOW. 'stories' newest first. ` +
		`Sections: ` + strings.Join(caps, "; ") + `. ` +
		`Each fact under 90 characters. Output ONLY a JSON object with exactly these keys, arrays of strings: ` +
		`core, loves, wary, people, life, stories, us. No prose, no code fences.`
}

func (m *Memory) consolidate() error {
	hist := m.tailHistory(60)
	if len(hist) == 0 {
		return nil
	}
	m.mu.Lock()
	oldNb := m.nb
	m.mu.Unlock()

	var sb strings.Builder
	for _, e := range hist {
		sb.WriteString("Her: " + e.User + "\nVector: " + e.Bot + "\n")
	}
	body := map[string]any{
		"model":                env("MODEL", "Qwen3.8 Flash Next"),
		"max_tokens":           1400,
		"temperature":          0.2,
		"stream":               false,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
		"messages": []map[string]string{
			{"role": "system", "content": consolSystem()},
			{"role": "user", "content": "Current notebook:\n" + oldNb.text() + "\n\nConversation:\n" + sb.String() + "\n\nUpdated JSON object:"},
		},
	}
	bb, _ := json.Marshal(body)
	url := strings.TrimRight(env("UPSTREAM", "http://llm-server:8080"), "/") + "/v1/chat/completions"
	client := &http.Client{Timeout: 90 * time.Second}
	resp, err := client.Post(url, "application/json", bytes.NewReader(bb))
	if err != nil {
		return err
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
		return errBadUpstream
	}
	nb := parseNotebook(out.Choices[0].Message.Content)
	if nb.total() == 0 {
		return errBadUpstream
	}
	m.mu.Lock()
	m.nb = nb
	m.pending = 0
	m.lastConsol = time.Now()
	m.saveProfileLocked()
	m.mu.Unlock()
	m.rotateHistory()
	log.Printf("memory: notebook updated, %d facts", nb.total())
	return nil
}

var errBadUpstream = &upstreamError{}

type upstreamError struct{}

func (*upstreamError) Error() string { return "bad upstream response" }

// parseNotebook tolerates code fences and stray prose; unknown section keys
// are folded into "life" rather than lost.
func parseNotebook(s string) notebook {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	i, j := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if i == -1 || j <= i {
		return newNotebook()
	}
	var raw map[string][]string
	if json.Unmarshal([]byte(s[i:j+1]), &raw) != nil {
		return newNotebook()
	}
	nb := newNotebook()
	known := map[string]bool{}
	for _, sec := range sections {
		known[sec.Key] = true
	}
	for k, v := range raw {
		if !known[k] {
			k = "life"
		}
		nb.Sections[k] = append(nb.Sections[k], v...)
	}
	return nb.enforce()
}

// Clear wipes profile + history (used by /memories/clear and the console).
func (m *Memory) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nb = newNotebook()
	m.pending = 0
	_ = os.Remove(filepath.Join(m.dir, "profile.json"))
	_ = os.Remove(filepath.Join(m.dir, "history.jsonl"))
	log.Printf("memory: cleared")
}

// SaveNotebook replaces the notebook wholesale (admin console edit).
// Caps/length limits are enforced in code, unknown section keys dropped.
func (m *Memory) SaveNotebook(in map[string][]string) int {
	known := map[string]bool{}
	for _, s := range sections {
		known[s.Key] = true
	}
	clean := map[string][]string{}
	for k, v := range in {
		if known[k] {
			clean[k] = v
		}
	}
	nb := notebook{Sections: clean}.enforce()
	m.mu.Lock()
	m.nb = nb
	m.saveProfileLocked()
	m.mu.Unlock()
	log.Printf("memory: notebook saved from admin console, %d facts", nb.total())
	return nb.total()
}

// ClearHistory wipes the raw transcript but keeps the notebook.
func (m *Memory) ClearHistory() {
	m.mu.Lock()
	m.pending = 0
	_ = os.Remove(filepath.Join(m.dir, "history.jsonl"))
	m.mu.Unlock()
	log.Printf("memory: transcript wiped (notebook kept)")
}

// HistoryStats returns transcript size and entry count.
func (m *Memory) HistoryStats() (int64, int) {
	b, err := os.ReadFile(filepath.Join(m.dir, "history.jsonl"))
	if err != nil {
		return 0, 0
	}
	n := 0
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return int64(len(b)), n
}

// Info returns consolidation bookkeeping for the console.
func (m *Memory) Info() (pending int, lastConsol time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pending, m.lastConsol
}

// Backup snapshots everything into one portable bundle.
func (m *Memory) Backup() bundle {
	m.mu.Lock()
	prof := map[string][]string{}
	for k, v := range m.nb.Sections {
		prof[k] = append([]string(nil), v...)
	}
	m.mu.Unlock()
	return bundle{Exported: time.Now().Format(time.RFC3339), Profile: prof, History: m.tailHistory(100000)}
}

// Restore replaces notebook (and optionally transcript) from a backup.
func (m *Memory) Restore(profile map[string][]string, hist []exchange) (facts, lines int, err error) {
	if profile == nil {
		return 0, 0, fmt.Errorf("backup has no notebook (profile)")
	}
	facts = m.SaveNotebook(profile)
	if hist != nil {
		var sb strings.Builder
		for _, e := range hist {
			b, merr := json.Marshal(e)
			if merr != nil {
				continue
			}
			sb.Write(b)
			sb.WriteByte('\n')
			lines++
		}
		tmp := filepath.Join(m.dir, "history.jsonl.tmp")
		if merr := os.WriteFile(tmp, []byte(sb.String()), 0o644); merr != nil {
			return facts, 0, merr
		}
		if merr := os.Rename(tmp, filepath.Join(m.dir, "history.jsonl")); merr != nil {
			return facts, 0, merr
		}
	}
	log.Printf("memory: restored from backup (%d facts, %d exchanges)", facts, lines)
	return facts, lines, nil
}

// rotation keeps the raw transcript bounded.
const (
	historyMaxBytes  = 2 << 20 // rotate above ~2 MB
	historyKeepLines = 3000
)

func (m *Memory) rotateHistory() {
	p := filepath.Join(m.dir, "history.jsonl")
	st, err := os.Stat(p)
	if err != nil || st.Size() < historyMaxBytes {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) <= historyKeepLines {
		return
	}
	keep := strings.Join(lines[len(lines)-historyKeepLines:], "\n") + "\n"
	tmp := p + ".tmp"
	if os.WriteFile(tmp, []byte(keep), 0o644) == nil {
		_ = os.Rename(tmp, p)
		log.Printf("memory: history rotated, kept %d exchanges", historyKeepLines)
	}
}
