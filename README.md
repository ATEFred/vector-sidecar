# vector-sidecar

A tiny, fully-local AI gateway for [wire-pod](https://github.com/kercre123/wire-pod)-hosted
Anki/Digital Dream Labs **Vector** robots. It sits between wire-pod and any
OpenAI-compatible LLM endpoint (llama.cpp, vLLM, Ollama, …) and upgrades a
plain text model into a personal companion for a child — with zero cloud
dependency.

```
Vector robot ──WiFi──> wire-pod (STT/TTS/SDK) ──> vector-sidecar ──> local LLM
     │   ▲                                         │
     └───┴── camera stream (silent one-frame glances) ── vision loop
                                       │
                        memory notebook · proactive speech
                        hide-and-seek game controller
                        admin console (:8085) · persona glue
```

Built as a reverse proxy so the upstream wire-pod image stays **completely
unmodified** — every extension lives here.

## What it does

### 1. Non-streaming thinking off + tag repair (the plumbing)
- Injects `chat_template_kwargs.enable_thinking=false` (Qwen3-style models
  otherwise spend minutes "thinking" before answering a child).
- Repairs broken wire-pod command tags in the SSE stream (models sometimes
  emit `cmd||param}}` without the opening `{{`), sentence-gated so streaming
  latency is untouched. Fail-open: anything unexpected passes through raw.
- **Inner-monologue leak filter**: some reasoning models occasionally write
  their chain-of-thought straight into the answer ("The user did not provide
  any input. I should respond…") *even with thinking disabled* — and it gets
  spoken to the child. The filter drops up to five leading meta-narration
  sentences at the single emit choke point (persona speech can never match
  its deliberately narrow patterns); a fully-meta answer is replaced with an
  in-character "say that again", and the diary records only what was spoken.

### 2. Conversation chaining (the magic)
wire-pod's prompt normally tells the model *"you are NOT in conversation
mode"*. The sidecar rewrites that note and guarantees a `{{newVoiceRequest}}`
at the end of every answer, so after each reply Vector re-opens his ears —
a child can keep talking without repeating the wake word. When the child
says **"bye bye" / "be quiet" / "that's all"**, the sidecar *strips* any
re-arm tag: he says goodnight once and goes silent.

### 3. Layered memory notebook (knows the kid, not the encyclopedia)
Every exchange is recorded to a JSONL diary; a background job asks the LLM
to fold it into a structured notebook with shelves of different lifetimes:

| shelf | cap | policy |
|---|---|---|
| `core` — name, age, family | 20 | only changes if contradicted |
| `loves` | 25 | merge, update |
| `wary` | 12 | keeps nuance ("scared of the vacuum… now okay") |
| `people` | 15 | sticky |
| `life` | 20 | what is true *now*, rolls over |
| `stories` | 15 | dated milestones, newest first |
| `us` | 15 | inside jokes, promises, **things she taught him** |

The whole notebook (≤ ~2k tokens) is injected into every future system
prompt — no RAG needed at this scale, and nothing ever leaves your network.

### 4. Proactive speech (he starts conversations)
When the house has been quiet for a while, during a configured day window,
the sidecar generates one short warm question flavored by the memory
notebook, and speaks it:

```
assume_behavior_control → wake → say_text → wait → release → trigger_wake_word
```

(The `behavior control` step is essential on firmware 2.0.1: SDK `SayText`
is silently ignored while the robot's own brain holds authority. Also:
every wire-pod SDK route needs `?serial=<ESN>`, and `say_text` always
answers "success" — the robot's voice is the only ground truth.)

Throttled: idle gap, min gap between questions, max per day, day window in
local time (`TZ` + embedded tzdata — containers are UTC by default).

### 6. Vision glances (he sees what's in front of him)
The sidecar grabs **one frame** from wire-pod's MJPEG camera stream (silent —
unlike `getImage` there is no 3-2-1 countdown or shutter animation), scales
it down and asks the local VLM for a JSON scene: `{child, adult, activity,
summary}`. The frame is discarded; only the caption lives in RAM.

- **Caption injection**: a `<what_you_just_saw>` note (< 5 min old) rides
  along in every conversation prompt, so mid-chat he can say *"is that the
  tower you built?"*.
- **Presence greeting**: on the child edge (nobody → child) he greets her by
  name, throttled and only when the house is quiet.
- **Scheduling discipline**: day window + minimum spacing + an *awake gate* —
  he never wakes the camera just to look, only peeks when a conversation
  happened recently. All analysis is local; nothing is stored (opt-in later).

Requires a **vision-capable** model (`Qwen3.8 Flash Next` is; the feature
degrades to silence if the model rejects images).

### 7. Hide-and-seek (game controller + clamped motion)
*"Vector, let's play hide and seek"* (or a console button) starts a
**deterministic FSM** — the LLM stays the commentator, motors must not wait
on tokens. He counts out loud, turns through four look directions (a silent
peek each, VLM answers `{"visible":..., "side":...}`), faces the child,
creeps closer, double-checks — then a happy wiggle and *"FOUND YOU!"*.
Miss six rounds or run out of time and he gives up graciously. Ends with
wheels stopped, behavior control released, ears re-opened.

Safety by construction: wheel speed clamped (~3× slower than max), every
movement burst ends with an explicit stop, hard time cap, console stop
button, and the firmware's cliff/obstacle avoidance keeps authority
underneath everything. (Navigation *to* a place does not exist in the
firmware SDK — this is single-room seek, which is where hide-and-seek with
a 6-year-old happens anyway.)

Voice trigger without touching robot firmware: wire-pod **custom intents**
(`exec` runs in the wire-pod container) simply wget the sidecar's
`/api/game/hide-seek` or `/api/game/stop`.

### 5. Admin console (browser, LAN-only, token-gated)
A single self-contained dark-mode page (no CDN, no JS deps):
view/edit the notebook shelf-by-shelf, wipe transcript or everything,
**backup / restore** everything as one JSON file, browse the raw diary,
see proactive status and fire a question manually.

```
GET  /                    the console (public shell; data needs the token)
GET  /api/status          counts, faces, proactive state
GET  /api/memories        full notebook
POST /api/memories        save edited notebook (caps enforced server-side)
GET  /api/backup          download notebook + diary as one JSON
POST /api/restore         replace from a backup file
POST /api/clear           wipe everything          POST /api/clear-history  diary only
POST /api/proactive-fire  ask a question right now
GET  /api/vision          last glance + eyes state   POST /api/vision-peek  look NOW
GET  /api/game            game status   POST /api/game/hide-seek | /api/game/stop
```

## Quick start

```bash
docker build -t vector-sidecar .
docker run -d --name vector-sidecar -p 8085:8082 \
  -e UPSTREAM=http://llm-server:8080 \
  -e WIREPOD_URL=http://wire-pod:8080 \
  -e MODEL="your-model-id" \
  -e TZ=Europe/Rome \
  -e FORCE_CONVERSATION=true \
  -e PROACTIVE=true \
  -e ADMIN_LISTEN=:8082 -e ADMIN_TOKEN=change-me \
  -v $(pwd)/memory:/memory \
  vector-sidecar
```

Then point wire-pod's knowledge-graph endpoint at `http://<this-host>:8081/v1`
(provider `custom`) and open `http://<this-host>:8085`.

## Configuration

| env | default | meaning |
|---|---|---|
| `UPSTREAM` | `http://llm-server:8080` | OpenAI-compatible endpoint |
| `LISTEN` | `:8081` | proxy listener (talks to wire-pod) |
| `WIREPOD_URL` | `http://wire-pod:8080` | wire-pod dashboard/API |
| `MODEL` | — | model id used for memory/proactive calls |
| `FORCE_CONVERSATION` | `false` | conversation chaining + mic re-arm |
| `MEMORY_DIR` | `/memory` | volume: `profile.json` + `history.jsonl` |
| `PROACTIVE` | `false` | let him start conversations |
| `PROACTIVE_WINDOW` | `09:00-20:00` | local hours (`TZ`!) |
| `PROACTIVE_IDLE` / `_MIN_GAP` / `_MAX_PER_DAY` | `30m` / `40m` / `8` | throttle |
| `ADMIN_LISTEN` | off | enable admin console listener |
| `ADMIN_TOKEN` | empty (no auth!) | bearer token for all console data |
| `VISION` | `false` | enable camera glances + captions |
| `VISION_WINDOW` | `15:30-19:30` | day window for scheduled peeks |
| `VISION_PEEK_MIN` | `20` | min minutes between scheduled peeks |
| `VISION_AWAKE_TTL` | `45m` | peek only if a conversation happened this recently |
| `GAME_MAX_SCANS` | `6` | search rounds before he gives up |
| `GAME_MAX_SECONDS` | `240` | hard cap on a game session |

## Tests

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.24-alpine go test ./...
```

Includes SSE replay tests (token-splitting, corrupt tags, goodbye
suppression), memory consolidation/parsing/rotation, close-intent
phrases, proactive scheduler decisions, and the admin API.

## Privacy notes

- Nothing leaves the LAN; frames/traffic flow only wire-pod ↔ sidecar ↔ your LLM.
- Camera frames are analyzed in RAM and discarded immediately — only the
  one-sentence caption survives, and it expires after 5 minutes.
- The child's diary can contain personal conversation — treat `memory/`
  like a photo archive, and set a real `ADMIN_TOKEN`.
- Memory facts are model-extracted; review the notebook in the console now
  and then.

## License

MIT
