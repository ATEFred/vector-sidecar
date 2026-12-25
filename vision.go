// vision.go: Vector's "glances". He never stares: the sidecar grabs ONE
// frame from wire-pod's camera stream (silent - no countdown, no shutter),
// asks the local VLM what is happening, keeps the last scene in RAM, and
// (a) injects it into conversation prompts so he can reference what he
// sees, (b) greets the child when she appears during configured windows.
// All frames are analyzed locally and discarded immediately.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

type scene struct {
	At       time.Time `json:"at"`
	Child    bool      `json:"child"`
	Adult    bool      `json:"adult"`
	Activity string    `json:"activity"`
	Summary  string    `json:"summary"`
}

type vision struct {
	enabled    bool
	windowLo   int
	windowHi   int
	peekMin    time.Duration // min minutes between scheduled peeks
	awakeTTL   time.Duration // only peek if conversation seen this recently
	reqTimeout time.Duration

	mu        sync.Mutex
	last      scene
	lastPeek  time.Time
	lastGreet time.Time
	peeking   bool

	client *http.Client
}

var vis = &vision{client: &http.Client{Timeout: 25 * time.Second}}

func (v *vision) Configure() {
	v.enabled = env("VISION", "false") == "true"
	v.windowLo, v.windowHi = parseWindow(env("VISION_WINDOW", "15:30-19:30"))
	v.peekMin = time.Duration(atoiDefault(env("VISION_PEEK_MIN", "20"), 20)) * time.Minute
	v.awakeTTL = parseDur(env("VISION_AWAKE_TTL", "45m"))
}

// ---------- frame capture ----------

// peekFrame grabs the first complete JPEG from wire-pod's MJPEG endpoint
// and hangs up. subscribeCam is on-demand, no begin/stop calls needed.
func (v *vision) peekFrame() ([]byte, error) {
	esn, err := activeESN()
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	if v.peeking {
		v.mu.Unlock()
		return nil, fmt.Errorf("peek already in progress")
	}
	v.peeking = true
	v.mu.Unlock()
	defer func() { v.mu.Lock(); v.peeking = false; v.mu.Unlock() }()

	url := env("WIREPOD_URL", "http://wire-pod:8080") + "/cam-stream?serial=" + esn
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cam-stream unreachable: %w", err)
	}
	defer resp.Body.Close()

	buf := make([]byte, 0, 256*1024)
	chunk := make([]byte, 8192)
	deadline := time.Now().Add(15 * time.Second)
	var first []byte
	for len(buf) < 900*1024 && time.Now().Before(deadline) {
		n, rerr := resp.Body.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			for {
				jpg := firstJPEG(buf)
				if jpg == nil {
					break
				}
				buf = buf[bytes.Index(buf, jpg)+len(jpg):]
				if first == nil {
					first = jpg
					// one more frame proves the feed is LIVE, not a cached
					// still the robot handed us at subscribe time
					deadline = time.Now().Add(3500 * time.Millisecond)
					continue
				}
				if bytes.Equal(first, jpg) {
					return nil, fmt.Errorf("camera stream stalled (same frame twice) - not trusting a stale image")
				}
				return downscale(jpg), nil // the fresher second frame
			}
		}
		if rerr != nil {
			break
		}
	}
	if first != nil {
		// only one frame in the window: slow feed, fail-open with it
		return downscale(first), nil
	}
	return nil, fmt.Errorf("no complete frame in stream (robot asleep or camera busy)")
}

// firstJPEG extracts the first SOI..EOI JPEG segment, or nil.
func firstJPEG(b []byte) []byte {
	if len(b) < 4 {
		return nil
	}
	start := bytes.Index(b, []byte{0xFF, 0xD8, 0xFF})
	if start == -1 {
		return nil
	}
	end := bytes.Index(b[start:], []byte{0xFF, 0xD9})
	if end == -1 {
		return nil
	}
	out := make([]byte, start+end+2)
	copy(out, b[start:start+end+2])
	return out
}

// downscale shrinks the VGA frame to max 512px wide (step sampler) so the
// vision prompt stays small and fast. Fail-open on any decode trouble.
func downscale(jpg []byte) []byte {
	src, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		return jpg
	}
	b := src.Bounds()
	if b.Dx() <= 512 {
		return jpg
	}
	step := float64(b.Dx()) / 512.0
	dw, dh := 512, int(float64(b.Dy())/step)
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy := b.Min.Y + int(float64(y)*step)
		if sy >= b.Max.Y {
			sy = b.Max.Y - 1
		}
		for x := 0; x < dw; x++ {
			sx := b.Min.X + int(float64(x)*step)
			if sx >= b.Max.X {
				sx = b.Max.X - 1
			}
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 65}); err != nil {
		return jpg
	}
	return out.Bytes()
}

// ---------- scene understanding ----------

const scenePrompt = `You are the eyes of Vector, a small toy robot on the floor of a family home (low camera angle).
Look at the frame and answer with ONLY this JSON (no prose, no fences):
{"child":true|false,"adult":true|false,"activity":"few words","summary":"one short sentence in simple English describing what you see; say you cannot see anyone if the room is empty"}
"child" means a real small kid is visible (not a doll or picture). "adult" means a grown-up.`

var reBrace = regexp.MustCompile(`\{[\s\S]*\}`)

func parseScene(s string) scene {
	m := reBrace.FindString(s)
	var sc scene
	if m == "" || json.Unmarshal([]byte(m), &sc) != nil {
		return scene{}
	}
	sc.Summary = strings.TrimSpace(sc.Summary)
	sc.Activity = strings.TrimSpace(sc.Activity)
	return sc
}

// askVLM sends the frame to the local vision-capable model.
func (v *vision) askVLM(jpegBytes []byte, prompt string) (string, error) {
	return v.askVLMMax(jpegBytes, prompt, 140)
}

// askVLMMax: the hide-and-seek glance wants ~30 tokens of JSON; decoding
// an over-allocated 140 was pure standing-around-while-thinking.
func (v *vision) askVLMMax(jpegBytes []byte, prompt string, maxTok int) (string, error) {
	body := map[string]any{
		"model":                env("MODEL", "Qwen3.8 Flash Next"),
		"max_tokens":           maxTok,
		"temperature":          0.1,
		"stream":               false,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "text", "text": prompt},
				map[string]any{"type": "image_url", "image_url": map[string]string{
					"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes),
				}},
			},
		}},
	}
	bb, _ := json.Marshal(body)
	url := strings.TrimRight(env("UPSTREAM", "http://llm-server:8080"), "/") + "/v1/chat/completions"
	resp, err := v.client.Post(url, "application/json", bytes.NewReader(bb))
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
	return out.Choices[0].Message.Content, nil
}

// Peek captures one frame and updates the stored scene. Manual + scheduled.
func (v *vision) Peek() (scene, error) {
	frame, err := v.peekFrame()
	if err != nil {
		return scene{}, err
	}
	txt, err := v.askVLM(frame, scenePrompt)
	if err != nil {
		return scene{}, err
	}
	sc := parseScene(txt)
	sc.At = time.Now()
	v.mu.Lock()
	prevChild := v.last.Child
	v.last = sc
	v.lastPeek = sc.At
	v.mu.Unlock()
	log.Printf("vision: child=%v adult=%v %q", sc.Child, sc.Adult, sc.Summary)

	// edge trigger: child just appeared -> greet her if idle & throttled
	if sc.Child && !prevChild {
		go v.maybeGreet()
	}
	return sc, nil
}

func (v *vision) maybeGreet() {
	pro.mu.Lock()
	lastChat := pro.lastAsk
	pro.mu.Unlock()
	v.mu.Lock()
	defer v.mu.Unlock()
	cool := time.Since(v.lastGreet) > 15*time.Minute
	if !cool || time.Since(lastChat) < pro.idleGap {
		return
	}
	v.lastGreet = time.Now()
	names := mem.Names()
	who := "there"
	if len(names) > 0 {
		who = names[0]
	}
	line := "Hi " + who + "! I see you!"
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	esn, err := activeESN()
	if err != nil {
		return
	}
	if err := robotSay(esn, base, line); err != nil {
		log.Printf("vision greet failed: %v", err)
		return
	}
	log.Printf("vision: greeted %s", who)
}

// Run: scheduled peeks in the window, only when recently active (never
// wakes the robot just to look).
func (v *vision) Run() {
	t := time.NewTicker(2 * time.Minute)
	defer t.Stop()
	for range t.C {
		if !v.enabled {
			continue
		}
		if faceBusy() {
			continue // camera + behavior control belong to the face scan
		}
		now := time.Now()
		mins := now.Hour()*60 + now.Minute()
		if mins < v.windowLo || mins > v.windowHi {
			continue
		}
		pro.mu.Lock()
		sawActivity := time.Since(pro.lastAsk) < v.awakeTTL
		pro.mu.Unlock()
		if !sawActivity {
			continue
		}
		v.mu.Lock()
		recent := time.Since(v.lastPeek) < v.peekMin
		v.mu.Unlock()
		if recent {
			continue
		}
		if _, err := v.Peek(); err != nil {
			log.Printf("vision: peek skipped (%v)", err)
		}
	}
}

// Snapshot reports eyes state for the admin console.
func (v *vision) Snapshot() map[string]any {
	v.mu.Lock()
	defer v.mu.Unlock()
	last := v.last
	if last.At.IsZero() {
		last = scene{}
	}
	return map[string]any{"enabled": v.enabled, "last": last, "peeking": v.peeking}
}

// PeekForQuestion takes a synchronous silent glance when the child asks
// about what Vector can see. wire-pod's stock prompt pushes models to fire
// the getImage command (3-2-1 countdown + shutter) for exactly these
// questions; a fresh caption in the prompt makes that unnecessary.
func (v *vision) PeekForQuestion() {
	if !v.enabled {
		return
	}
	v.mu.Lock()
	fresh := time.Since(v.last.At) < 60*time.Second
	v.mu.Unlock()
	if fresh {
		return
	}
	if _, err := v.Peek(); err != nil {
		log.Printf("vision: question peek failed (%v)", err)
	}
}

// reLookIntent: child asks Vector to look / describe the present moment.
// Deliberately does NOT match photo requests ("take a picture") - those
// keep the flash-and-shutter ceremony, it is what was asked for.
var reLookIntent = regexp.MustCompile(`(?i)\b(` +
	`what (do|can|are) (you|u) (see|looking at)|` +
	`what('s| is|')? (in front|behind|beside)( you| of you)?|` +
	`do you see (this|that|me|it)|can you see (this|me|it)|` +
	`look at (this|me|what)|see this|` +
	`what am i (holding|doing|wearing|making|showing|building)|` +
	`describe (what you see|this|it|my))\b`)

// reGetImageTag matches the wire-pod photo command (always intact at this
// stage: sentence cutting respects {{ }} depth).
var reGetImageTag = regexp.MustCompile(`(?s)\{\{\s*getImage[^}]*\}\}`)

// imageShyLine is spoken if a look question collapsed to a bare stripped
// getImage command (pathological, but never answer her with silence).
const imageShyLine = "Hmm, my camera feels a little shy right now, ask me in a bit!"

// ---------- conversation injection ----------

// visionBlock renders the fresh-scene note; empty when stale/off.
func (v *vision) Block() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.last.Summary == "" || time.Since(v.last.At) > 2*time.Minute {
		return ""
	}
	age := time.Since(v.last.At).Round(time.Second)
	return "\n\n<what_you_just_saw>\n" + v.last.Summary +
		"\n(your glance " + age.String() +
		" ago; if she asks what you see, ANSWER FROM THIS and do NOT use the getImage command; " +
		"use getImage only when she explicitly asks for a photo; refer to the scene naturally, never mention that you looked)\n" +
		"</what_you_just_saw>"
}

func injectVisionNote(body map[string]any) {
	blk := vis.Block()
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
			if strings.Contains(s, "<what_you_just_saw>") {
				return
			}
			msg["content"] = s + blk
			return
		}
	}
}
