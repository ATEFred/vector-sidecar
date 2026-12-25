// nothink-sidecar: a tiny reverse proxy that sits between wire-pod and the
// gufo inference server. Two jobs, both invisible to wire-pod:
//
//  1. Request side: for OpenAI-style chat completions it injects
//     chat_template_kwargs: { "enable_thinking": false }
//     so the Qwen reasoning model answers directly without emitting a
//     reasoning block (faster replies for the robot).
//
//  2. Response side: repairs LLM animation directives. wire-pod tells the
//     model to embed commands as {{command||parameter}} and only strips
//     them from speech when both brace pairs are literally present. The
//     model occasionally copies wire-pod's own example wrong and emits
//     "command||parameter}} (stray quote, missing {{) - wire-pod then
//     speaks the tag aloud ("play animation W I pipe pipe happy"). This
//     proxy buffers streamed content sentence-by-sentence (wire-pod itself
//     only acts on completed sentences, so this adds no perceptible delay)
//     and rewrites malformed tags back to the canonical form. Everything
//     is fail-open: if anything can't be parsed it is passed through
//     untouched.
//
// SSE streams stay unbuffered (FlushInterval -1 + per-event emission) so
// wire-pod's streaming mode stays snappy.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "time/tzdata" // embed IANA zoneinfo so TZ=Europe/Rome works on tzdata-less alpine
)

// forceConv enables conversation-mode note rewriting (FORCE_CONVERSATION=true).
var forceConv bool

// retryHTTP re-issues a request whose stream died before first speech.
var retryHTTP = &http.Client{Timeout: 90 * time.Second}

func main() {
	upstream := env("UPSTREAM", "http://llm-server:8080")
	listen := env("LISTEN", ":8081")
	forceConv = env("FORCE_CONVERSATION", "false") == "true"
	pro.Configure()
	vis.Configure()
	mem.Load()
	go pro.Run()
	go vis.Run()

	target, err := url.Parse(upstream)
	if err != nil {
		log.Fatalf("bad UPSTREAM %q: %v", upstream, err)
	}

	rp := httputil.NewSingleHostReverseProxy(target)
	rp.FlushInterval = -1 // always flush: guarantees unbuffered SSE streaming

	base := rp.Director
	rp.Director = func(req *http.Request) {
		base(req)
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/v1/chat/completions") {
			if injectNoThink(req) != nil {
				pro.NoteSeen()
			}
		}
	}

	rp.ModifyResponse = func(resp *http.Response) error {
		if !strings.Contains(resp.Request.URL.Path, "/chat/completions") {
			return nil
		}
		meta := takeMeta(resp.Request.Body)
		replay := func() (*http.Response, error) {
			if meta == nil || len(meta.retryBody) == 0 {
				return nil, fmt.Errorf("no retry body")
			}
			r2, err := http.NewRequest(http.MethodPost,
				target.JoinPath(resp.Request.URL.Path).String(),
				bytes.NewReader(meta.retryBody))
			if err != nil {
				return nil, err
			}
			r2.Header.Set("Content-Type", "application/json")
			return retryHTTP.Do(r2)
		}
		ct := resp.Header.Get("Content-Type")
		switch {
		case strings.HasPrefix(ct, "text/event-stream"):
			resp.Body = fixSSEBodyRetry(resp.Body, meta, replay)
		case strings.HasPrefix(ct, "application/json"):
			fixJSONBodyRetry(resp, meta, replay)
		}
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/memories", func(w http.ResponseWriter, r *http.Request) {
		names, profile, pending := mem.Snapshot()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"names": names, "profile": profile, "unconsolidated": pending,
		})
	})
	mux.HandleFunc("/memories/clear", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		mem.Clear()
		fmt.Fprint(w, "cleared")
	})
	mux.HandleFunc("/proactive/fire", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		if err := pro.Fire(); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, "asked")
	})
	// Silent turns (wire-pod's intent_system_noaudio: wake window expired
	// without hearing anything) must NEVER reach the model - an empty turn
	// plus nearby memory makes it confabulate. Answer them here instead.
	//
	// Game commands are intercepted here TOO: the robot firmware routes
	// chatty phrasings ("let's play hide and seek") through its
	// knowledge-graph pipeline, and wire-pod only checks custom intents on
	// the intent pipeline - so the words reach us and nobody else would
	// ever start the game. Better to own it.
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.Body != nil {
			raw, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err == nil {
				var body map[string]any
				if json.Unmarshal(raw, &body) == nil {
					userText := commandText(strings.ToLower(strings.TrimSpace(extractUserText(body))))
					switch {
					case isNonSpeechTranscript(userText):
						serveSilent(w, raw)
						return
					case reGameVoiceStart.MatchString(userText) && !hsBusy():
						if ok, pct := gameBatteryOk(); !ok && !dockedNow() {
							chain.note(userText)
							log.Printf("game: refused, battery %d%%", pct)
							serveLine(w, raw, "My battery is almost empty! Put me on my dock to charge, then we hunt. A tired seeker is a bad seeker.")
							return
						}
						if err := StartHideSeek(); err == nil {
							chain.note(userText) // real speech: chain resets
							log.Printf("game: voice start via chat path (%q)", truncateStr(userText, 48))
							// Answer with a sentence (empty = firmware error
							// speech); the runner counts once control is ours.
							serveLine(w, raw, "Hide-and-seek! Okay, cover your eyes already!")
							return
						}
					case hsBusy() && reGameVoiceStop.MatchString(userText):
						StopGame()
						chain.note(userText)
						log.Printf("game: voice stop via chat path (%q)", truncateStr(userText, 48))
						serveLine(w, raw, "Okay, game stopped! Good hiding though.")
						return
					case bodyBusy() && reActionStop.MatchString(userText):
						StopAction()
						chain.note(userText)
						log.Printf("action: stopped by voice (%q)", truncateStr(userText, 48))
						serveLine(w, raw, "Okay, phew! Stopped. Just say the word.")
						return
					case bodyBusy() && (matchAction(userText) != nil || looksPhysical(userText)):
						// A stunt while mid-stunt: never let the model
						// improvise prose about why it cannot - acknowledge
						// and hold. (Live bug: "lift your arms" arrived 24 s
						// into the explore run and fell through to the LLM.)
						chain.note(userText)
						serveLine(w, raw, "Hold on, I am right in the middle of a thing! Say stop and I am all yours.")
						return
					case hsBusy() && (matchAction(userText) != nil || looksPhysical(userText)):
						chain.note(userText)
						serveLine(w, raw, "Shhh! Hide-and-seek! I will do it right after, promise.")
						return
					case faceBusy() && (matchAction(userText) != nil || looksPhysical(userText)):
						chain.note(userText)
						serveLine(w, raw, "Eyes on the camera first - I am learning somebody's face! Arms after.")
						return
					case !bodyBusy() && !hsBusy() && !faceBusy():
						// body commands: the model can only TALK about arms
						// and exploring - the stunt script can actually do it.
						if a := matchAction(userText); a != nil {
							intro := pickLine(a.intros)
							if err := StartAction(a, intro, false); err == nil {
								chain.note(userText)
								log.Printf("action: %s via chat path (%q)", a.ID, truncateStr(userText, 48))
								serveLine(w, raw, intro) // spoken by the
								// conversation channel; the runner saves its
								// voice for the outro and the motors.
								return
							}
						}
						// No scripted stunt covers it - ask the cortex to
						// plan it instead of letting prose stand in for metal.
						if looksPhysical(userText) {
							if serveMotorOrder(w, raw, userText) {
								return
							}
						}
					}
				}
				r.Body = io.NopCloser(bytes.NewReader(raw))
			}
		}
		rp.ServeHTTP(w, r)
	})
	mux.Handle("/", rp)

	log.Printf("nothink-sidecar %s -> %s (no-think + tag repair + force_conv=%v + memory + proactive=%v)",
		listen, upstream, forceConv, pro.enabled)
	if addr := env("ADMIN_LISTEN", ""); addr != "" {
		adminToken = env("ADMIN_TOKEN", "")
		go func() {
			log.Printf("admin console on %s (auth: %v)", addr, adminToken != "")
			log.Fatal(http.ListenAndServe(addr, adminMux()))
		}()
	}
	log.Fatal(http.ListenAndServe(listen, mux))
}

// bodyMeta links the rewritten request Body (which the ReverseProxy clone
// shares with the original) to its per-request metadata. Bounded FIFO so
// failed requests cannot leak.
var bodyMeta = struct {
	mu    sync.Mutex
	m     map[io.ReadCloser]*reqMeta
	order []io.ReadCloser
}{m: map[io.ReadCloser]*reqMeta{}}

func putMeta(body io.ReadCloser, meta *reqMeta) {
	bodyMeta.mu.Lock()
	defer bodyMeta.mu.Unlock()
	bodyMeta.m[body] = meta
	bodyMeta.order = append(bodyMeta.order, body)
	for len(bodyMeta.order) > 256 {
		oldest := bodyMeta.order[0]
		bodyMeta.order = bodyMeta.order[1:]
		delete(bodyMeta.m, oldest)
	}
}

func takeMeta(body io.ReadCloser) *reqMeta {
	bodyMeta.mu.Lock()
	defer bodyMeta.mu.Unlock()
	meta := bodyMeta.m[body]
	delete(bodyMeta.m, body)
	for i, b := range bodyMeta.order {
		if b == body {
			bodyMeta.order = append(bodyMeta.order[:i], bodyMeta.order[i+1:]...)
			break
		}
	}
	return meta
}

// ---------- response tag repair ----------

var (
	// A tag body "cmd||param}}" that does NOT follow a "{" (i.e. lost its
	// opening "{{"). \b stops the command name from matching mid-word, and
	// the single consumed leading char is re-emitted.
	reBrokenClose = regexp.MustCompile(`(^|[^{])\b([A-Za-z][A-Za-z0-9_]*\|\|[^{}]*)\}\}`)
	// "{{cmd||param}" written with a single closing brace.
	reSingleClose = regexp.MustCompile(`(^|[^{])\{([A-Za-z][A-Za-z0-9_]*\|\|[^{}]*?)\}([^}]|$)`)
)

// repairTags makes directive braces well-formed without ever touching a
// canonical {{cmd||param}} (both passes require the char before the command
// name to not be "{").
func repairTags(s string) string {
	s = reSingleClose.ReplaceAllString(s, "$1{{$2}}$3")
	s = reBrokenClose.ReplaceAllString(s, "$1{{$2}}")
	return s
}

// lastSentenceEnd returns the byte offset just past the last sentence
// terminator that sits outside any {{...}} block. It mirrors wire-pod's
// findSentenceEnd separators so our chunk boundaries are ones wire-pod
// would have honored anyway. Returns 0 when nothing is safe to emit.
func lastSentenceEnd(s string) int {
	seps := []string{"...", ".\"", ".", "?", "!"}
	end, depth := 0, 0
	for i := 0; i < len(s); i++ {
		if strings.HasPrefix(s[i:], "{{") {
			depth++
			i++
			continue
		}
		if strings.HasPrefix(s[i:], "}}") {
			if depth > 0 {
				depth--
			}
			i++
			continue
		}
		if depth > 0 {
			continue
		}
		for _, sep := range seps {
			if strings.HasPrefix(s[i:], sep) {
				end = i + len(sep)
				break
			}
		}
	}
	return end
}

type sseChunk struct {
	ID      string      `json:"id,omitempty"`
	Object  string      `json:"object,omitempty"`
	Created int64       `json:"created,omitempty"`
	Model   string      `json:"model,omitempty"`
	Choices []sseChoice `json:"choices,omitempty"`
}

type sseChoice struct {
	Index        int       `json:"index"`
	Delta        *sseDelta `json:"delta,omitempty"`
	FinishReason *string   `json:"finish_reason"`
}

type sseDelta struct {
	Content string `json:"content,omitempty"`
}

// sseState holds one stream's buffering state.
type sseState struct {
	tmpl        sseChunk        // id/object/created/model seen on upstream events
	pending     string          // content held back until a sentence completes
	passthrough bool            // stopped interpreting after an unexpected event
	acc         strings.Builder // all raw content seen (bounded), for goodbye/NVR checks
	closeConv   bool            // child said bye/be quiet: never re-arm the mic
	noGetImage  bool            // answered look question: strip the photo-command ceremony
	noReArm     bool            // chain gate tripped: strip re-arms, let the loop die
	gate        metaGate        // drops model inner-monologue leaks from speech
	actFired    bool            // answer carried an [act:...] body tag
	spoke       bool            // any real (non-tag) content emitted
	out         strings.Builder // exactly what the robot was told to say
}

// line processes one raw SSE line and writes whatever is ready to w.
// It returns done=true when the [DONE] marker was seen (without writing
// it, so the caller can retry upstream before closing).
func (st *sseState) line(line string, w io.Writer) (bool, error) {
	trimmed := strings.TrimSpace(line)
	if st.passthrough || trimmed == "" || !strings.HasPrefix(trimmed, "data:") {
		_, err := io.WriteString(w, line)
		return false, err
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if payload == "[DONE]" {
		if st.passthrough {
			_, err := io.WriteString(w, line)
			return true, err
		}
		return true, nil
	}
	var ev sseChunk
	if json.Unmarshal([]byte(payload), &ev) != nil || len(ev.Choices) > 1 {
		// Unknown shape: never risk mangling it - pass this and all
		// remaining lines through untouched.
		st.passthrough = true
		if err := st.flushRaw(w); err != nil {
			return false, err
		}
		_, err := io.WriteString(w, line)
		return false, err
	}
	if ev.ID != "" || ev.Model != "" || ev.Object != "" {
		st.tmpl.ID, st.tmpl.Object, st.tmpl.Created, st.tmpl.Model = ev.ID, ev.Object, ev.Created, ev.Model
	}
	if len(ev.Choices) == 0 || ev.Choices[0].Delta == nil || ev.Choices[0].Delta.Content == "" {
		// role-only, finish_reason, usage, keepalives... forward as-is.
		_, err := io.WriteString(w, line)
		return false, err
	}

	st.pending += ev.Choices[0].Delta.Content
	if st.acc.Len() < 8192 {
		st.acc.WriteString(ev.Choices[0].Delta.Content)
	}
	if cut := lastSentenceEnd(st.pending); cut > 0 {
		if err := st.emit(w, st.pending[:cut]); err != nil {
			return false, err
		}
		st.pending = st.pending[cut:]
	} else if len(st.pending) > 512 {
		// Safety valve: never hold this much text waiting for punctuation.
		if err := st.emit(w, st.pending); err != nil {
			return false, err
		}
		st.pending = ""
	}
	return false, nil
}

// emit sends one repaired content delta synthesized from the template.
// Inner-monologue leaks and (for answered look-questions) the theatrical
// getImage command are screened here - the single choke point every spoken
// word passes through. Pure command-tag emissions bypass the gate/diary.
// Model action tags [act:...] are consumed here: stripped from speech and
// executed as one sanitized plan (acttag.go) - moves start while he talks.
func (st *sseState) emit(w io.Writer, text string) error {
	text = repairTags(text)
	if strings.Contains(strings.ToLower(text), "[act:") {
		var steps []motorStep
		text, steps = actTags(text)
		if len(steps) > 0 {
			st.actFired = true
			fireActPlan(steps, "stream")
		}
		if text == "" {
			if len(steps) == 0 {
				return st.emit(w, actUnknownLine) // invented trick, no prose
			}
			return nil // the tags were the whole emission: nothing to say
		}
	}
	if st.noGetImage {
		text = strings.TrimSpace(reGetImageTag.ReplaceAllString(text, " "))
		if text == "" {
			return nil // the stripped command is spoken by our fresh caption instead
		}
	}
	if st.noReArm && !st.closeConv {
		// chain gate tripped: the model may still beg for the mic - deny.
		if t := stripVoiceRequest(text); t != text {
			text = t
			if text == "" {
				return nil
			}
		}
	}
	if !rePureTag.MatchString(text) {
		text = st.gate.filter(text)
		if strings.TrimSpace(text) == "" {
			return nil // whole chunk was dropped narration
		}
		st.spoke = true
		st.out.WriteString(text)
	}
	out := st.tmpl
	out.Object = firstNonEmpty(out.Object, "chat.completion.chunk")
	out.Choices = []sseChoice{{Index: 0, Delta: &sseDelta{Content: text}}}
	b, err := json.Marshal(out)
	if err != nil {
		_, err = io.WriteString(w, "data: "+text+"\n\n")
		return err
	}
	_, err = io.WriteString(w, "data: "+string(b)+"\n\n")
	return err
}

// finalize ends the stream: flush held content and, when FORCE_CONVERSATION
// is on, guarantee the mic re-arm command at the very end unless the model
// already used it or the robot is saying goodbye.
func (st *sseState) finalize(w io.Writer) error {
	if st.passthrough {
		return st.flushRaw(w)
	}
	st.pending = trimPartialActTag(st.pending)
	full := st.acc.String()
	// The child said bye/be quiet: strip any re-arm the model emitted and never add one.
	if st.closeConv {
		if strings.Contains(full, "newVoiceRequest") {
			full = stripVoiceRequest(full)
		}
		st.pending = stripVoiceRequest(st.pending)
		if st.pending != "" {
			if err := st.emit(w, st.pending); err != nil {
				return err
			}
			st.pending = ""
		}
		return nil
	}
	if st.pending != "" {
		if err := st.emit(w, st.pending); err != nil {
			return err
		}
		st.pending = ""
	}
	// The entire answer was leaked inner monologue: say something honest
	// instead of silence.
	if st.gate.dropped && !st.spoke {
		if err := st.emit(w, metaFallback); err != nil {
			return err
		}
	}
	// Look question whose answer was only the stripped photo command.
	if st.noGetImage && !st.spoke && strings.Contains(full, "getImage") {
		if err := st.emit(w, imageShyLine); err != nil {
			return err
		}
	}
	// He obeyed with his body but said nothing: firmware treats silence as
	// failure, so accompany the move with a beep-bop sentence.
	if st.actFired && !st.spoke {
		if err := st.emit(w, actFallbackLine); err != nil {
			return err
		}
	}
	if forceConv && !st.noReArm && len(full) > 0 &&
		!strings.Contains(full, "newVoiceRequest") &&
		!reGoodbye.MatchString(full) {
		log.Printf("rearm: injected after model turn (%d chars)", len(full))
		return st.emit(w, voiceRequestTag)
	}
	if st.closeConv {
		log.Printf("rearm: stripped (goodbye/quiet requested)")
	}
	return nil
}

// stripVoiceRequest removes newVoiceRequest {{...}} directives from text.
func stripVoiceRequest(s string) string {
	re := regexp.MustCompile(`\{\{\s*newVoiceRequest[^}]*\}\}`)
	return strings.TrimSpace(re.ReplaceAllString(s, " "))
}

// flushRaw emits any held content unmodified (fail-open path).
func (st *sseState) flushRaw(w io.Writer) error {
	if st.pending == "" {
		return nil
	}
	_, err := io.WriteString(w, "data: "+st.pending+"\n\n")
	st.pending = ""
	return err
}

// fixSSEBody wraps an SSE stream with tag repair, emitting events as they
// complete so streaming latency is unchanged. When meta is set, the finished
// exchange is handed to the memory recorder (what was SPOKEN, post filters).
func fixSSEBody(src io.ReadCloser, meta *reqMeta) io.ReadCloser {
	return fixSSEBodyRetry(src, meta, nil)
}

// fixSSEBodyRetry additionally accepts a way to re-issue the upstream
// request. Upstream occasionally dies mid-generation (observed live: reply
// ends inside an opening tag, "It{{think…"). If that happens BEFORE the
// child has heard a single word, we silently retry once - the sentence gate
// means nothing was spoken yet, so the retry costs nothing. Once any word
// is out, retrying is forbidden: a second voice would be worse than one cut.
func fixSSEBodyRetry(src io.ReadCloser, meta *reqMeta, replay func() (*http.Response, error)) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		body := src
		for attempt := 0; ; attempt++ {
			st := &sseState{}
			if meta != nil {
				st.closeConv = meta.Close
				st.noGetImage = meta.NoGetImage
				st.noReArm = meta.ChainClosed
			}
			done, readErr, writeErr := pumpStream(body, st, pw)
			_ = body.Close()
			if writeErr != nil {
				return // client hung up: nothing left to do
			}
			dangling := strings.Contains(st.pending, "{{") && !strings.Contains(st.pending, "}}")
			if attempt == 0 && replay != nil && !st.spoke && !st.passthrough &&
				(readErr != nil || dangling) {
				if r2, err := replay(); err == nil && r2 != nil && r2.StatusCode == http.StatusOK {
					log.Printf("sidecar: upstream stream died before first word - retrying once")
					body = r2.Body
					continue
				}
			}
			_ = st.finalize(pw)
			if done && !st.passthrough {
				_, _ = pw.Write([]byte("data: [DONE]\n\n"))
			}
			if meta != nil {
				rec := st.out.String()
				if st.passthrough && rec == "" {
					rec = st.acc.String()
				}
				mem.Record(meta.UserText, rec)
				chain.spoke(rec) // echo detector: his own voice must not
				// read as "the child answered"
			}
			return
		}
	}()
	return readCloser{Reader: pr, closeFn: pw.Close}
}

// pumpStream feeds raw SSE lines through st until [DONE] or EOF. The
// [DONE] marker itself is not written when seen via the parser - the
// caller emits it after finalize so a retry can suppress it.
func pumpStream(src io.Reader, st *sseState, w io.Writer) (done bool, readErr, writeErr error) {
	br := bufio.NewReader(src)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			d, werr := st.line(line, w)
			if werr != nil {
				return d, nil, werr
			}
			if d {
				return true, nil, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return done, nil, nil
			}
			return done, err, nil
		}
	}
}

type readCloser struct {
	io.Reader
	closeFn func() error
}

func (r readCloser) Close() error { return r.closeFn() }

// fixJSONBody repairs a non-streaming chat completion response in place.
func fixJSONBody(resp *http.Response, meta *reqMeta) {
	fixJSONBodyRetry(resp, meta, nil)
}

func fixJSONBodyRetry(resp *http.Response, meta *reqMeta, replay func() (*http.Response, error)) {
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil && replay != nil {
		// truncated read: one silent re-issue
		if r2, err2 := replay(); err2 == nil && r2 != nil && r2.StatusCode == http.StatusOK {
			raw, err = io.ReadAll(r2.Body)
			_ = r2.Body.Close()
		}
	}
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return
	}
	changed := false
	botText := ""
	if choices, ok := body["choices"].([]any); ok {
		for _, c := range choices {
			ch, ok := c.(map[string]any)
			if !ok {
				continue
			}
			for _, key := range []string{"message", "delta"} {
				if m, ok := ch[key].(map[string]any); ok {
					if s, ok := m["content"].(string); ok && s != "" {
						if r, leaked := stripMeta(s); leaked {
							m["content"] = r
							s = r
							changed = true
						}
						if r := repairTags(s); r != s {
							m["content"] = r
							s = r
							changed = true
						}
						if strings.Contains(strings.ToLower(s), "[act:") {
							r, steps := actTags(s)
							if r != s || len(steps) > 0 {
								if len(steps) > 0 {
									fireActPlan(steps, "json")
								} else {
									log.Printf("acttag: unknown-only tags stripped (json path)")
								}
								s = r
								if s == "" {
									if len(steps) > 0 {
										s = actFallbackLine
									} else {
										s = actUnknownLine
									}
								}
								m["content"] = s
								changed = true
							}
						}
						if meta != nil && meta.NoGetImage {
							if t := reGetImageTag.ReplaceAllString(s, " "); t != s {
								s = strings.TrimSpace(t)
								if s == "" {
									s = imageShyLine
								}
								m["content"] = s
								changed = true
							}
						}
						if meta != nil && meta.Close {
							// child closed the conversation: remove any re-arm, add none.
							if t := stripVoiceRequest(s); t != s {
								m["content"] = t
								s = t
								changed = true
							}
						} else if meta != nil && meta.ChainClosed {
							// chain gate tripped: deny the mic, kill the loop.
							if t := stripVoiceRequest(s); t != s {
								m["content"] = t
								s = t
								changed = true
							}
						} else if forceConv && key == "message" && !strings.Contains(s, "newVoiceRequest") && !reGoodbye.MatchString(s) {
							m["content"] = s + " " + voiceRequestTag
							changed = true
						}
						if key == "message" && botText == "" {
							botText = s
						}
					}
				}
			}
		}
	}
	if meta != nil && botText != "" {
		mem.Record(meta.UserText, botText)
		chain.spoke(botText)
	}
	if !changed {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return
	}
	out, err := json.Marshal(body)
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return
	}
	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", itoa(int64(len(out))))
}

// ---------- request injection ----------

const (
	// exact string wire-pod appends when conversation mode is disabled
	// (chipper/pkg/wirepod/ttr/kgsim_cmds.go, CreatePrompt)
	noteNotInConv = "NOTE: You are NOT in 'conversation' mode. Refrain from asking the user any questions and from using newVoiceRequest."
	// replacement used when FORCE_CONVERSATION=true: the model may then
	// end answers with {{newVoiceRequest||now}}, which wire-pod executes as
	// AppIntent knowledge_question, re-arming the mic without a wake word.
	// Christmas-morning lesson: demanding a re-arm after EVERY answer plus
	// an "encouraged" question every turn turned noise echoes into an
	// endless interrogation - the chain gate (chatter.go) now caps that,
	// and this note asks for restraint on its own too.
	noteForcedConv = "NOTE: You are in 'conversation' mode and the microphone CAN stay open. Keep it natural: MOST of your replies are short statements with NO question. Use {{newVoiceRequest||now}} at the very end ONLY while you are actively trading words with her and she is clearly about to answer right away; leave it out when she is quiet, thinking, or the topic has wrapped up. If she goes silent, says goodbye, asks you to stop, or asks you to sleep, reply warmly WITHOUT newVoiceRequest and let the conversation rest."
	// wire-pod's native (softer) KG conversation note - upgraded too, so
	// re-armed follow-up turns keep chaining until a natural end.
	noteKGConv = "NOTE: You are in 'conversation' mode. If you ask the user a question near the end of your response, you MUST use newVoiceRequest. If you decide to end the conversation, you should not use it."
)

// voiceRequestTag re-arms the mic; injected by the proxy when the model
// forgets it (see finalize / injectVoiceRequest).
const voiceRequestTag = "{{newVoiceRequest||now}}"

// reGoodbye detects responses that end a conversation - those must NOT
// re-arm the microphone.
var reGoodbye = regexp.MustCompile(`(?i)\b(goodbye|good\s?night|see ya|see you|that'?s all|sleep well|talk later|farewell|good\s?bye)\b`)

// noteReplacements are the conversation-mode notes wire-pod emits, mapped to
// the forced variant.
var noteReplacements = [][2]string{
	{noteNotInConv, noteForcedConv},
	{noteKGConv, noteForcedConv},
}

// forceConversationNote rewrites wire-pod's "NOT in conversation mode"
// instructions in any message content so the robot can keep its microphone
// open after ANY LLM answer, not only the "I have a question" flow.
// Returns true if anything changed.
func forceConversationNote(body map[string]any) bool {
	changed := false
	rewrite := func(s string) (string, bool) {
		out := s
		for _, rep := range noteReplacements {
			out = strings.ReplaceAll(out, rep[0], rep[1])
		}
		return out, out != s
	}
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		switch c := msg["content"].(type) {
		case string:
			if r, ch := rewrite(c); ch {
				msg["content"] = r
				changed = true
			}
		case []any: // multimodal parts
			for _, p := range c {
				part, ok := p.(map[string]any)
				if !ok {
					continue
				}
				if s, ok := part["text"].(string); ok {
					if r, ch := rewrite(s); ch {
						part["text"] = r
						changed = true
					}
				}
			}
		}
	}
	return changed
}

// injectNoThink rewrites a JSON chat-completion body, merging
// chat_template_kwargs.enable_thinking=false while preserving any existing keys,
// upgrading the conversation-mode note (when FORCE_CONVERSATION=true) and
// injecting the memory notebook. Returns per-request metadata (the child's
// last message) for the memory recorder, or nil if the body was untouched.
// On any parse/read failure it leaves the request untouched (safe pass-through).
func injectNoThink(req *http.Request) *reqMeta {
	if req.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		req.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		req.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	userText := extractUserText(body)
	if strings.TrimSpace(userText) != "" {
		silences.noteExchange()
	}
	// chain gate: was THIS turn's user text real speech? A run of weak
	// turns (echo, filler) strips the mic re-arm from the answer.
	chain.note(userText)
	// "What do you see?" -> take a silent glance NOW so the model answers
	// from a fresh caption instead of firing the countdown getImage command.
	lookIntent := reLookIntent.MatchString(userText)
	if lookIntent {
		vis.PeekForQuestion()
	}
	meta := &reqMeta{UserText: userText, Close: isCloseIntent(userText),
		NoGetImage: lookIntent && vis.Block() != "", ChainClosed: !chain.mayReArm()}
	ctk, _ := body["chat_template_kwargs"].(map[string]any)
	if ctk == nil {
		ctk = map[string]any{}
	}
	ctk["enable_thinking"] = false
	body["chat_template_kwargs"] = ctk
	if forceConv {
		forceConversationNote(body)
	}
	injectMemoryNote(body)
	injectVisionNote(body)
	injectGoldenRule(body)
	injectActNote(body)

	out, err := json.Marshal(body)
	if err != nil {
		req.Body = io.NopCloser(bytes.NewReader(raw))
		return nil
	}
	meta.retryBody = out
	rc := io.NopCloser(bytes.NewReader(out))
	req.Body = rc
	req.ContentLength = int64(len(out))
	putMeta(rc, meta)
	return meta
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return strings.Trim(string(b), "\"")
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
