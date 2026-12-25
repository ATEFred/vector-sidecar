// admin.go: tiny single-page web console for Vector's memory + proactive
// behavior, served on its own listener (ADMIN_LISTEN) so the LLM proxy port
// stays private to the docker network. LAN-only, optional bearer token
// (ADMIN_TOKEN). View/edit the notebook, backup & restore everything as one
// JSON file, browse or wipe the raw transcript, fire a proactive question.
package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"
)

var adminToken string

type bundle struct {
	Exported string              `json:"exported"`
	Profile  map[string][]string `json:"profile"`
	History  []exchange          `json:"history"`
}

func adminGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if adminToken != "" {
			tok := r.Header.Get("X-Admin-Token")
			if tok == "" {
				tok = r.URL.Query().Get("token")
			}
			if subtle.ConstantTimeCompare([]byte(tok), []byte(adminToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func handleStatus(w http.ResponseWriter, _ *http.Request) {
	names, profile, pending := mem.Snapshot()
	type secMeta struct {
		Key   string `json:"key"`
		Label string `json:"label"`
		Cap   int    `json:"cap"`
		Count int    `json:"count"`
	}
	secs := make([]secMeta, 0, len(sections))
	facts := 0
	for _, s := range sections {
		c := len(profile[s.Key])
		facts += c
		secs = append(secs, secMeta{Key: s.Key, Label: s.Label, Cap: s.Cap, Count: c})
	}
	bytes, lines := mem.HistoryStats()
	pending, lastConsol := mem.Info()
	writeJSON(w, map[string]any{
		"names": names, "sections": secs, "facts": facts,
		"pending": pending, "last_consolidation": lastConsol,
		"history_bytes": bytes, "history_lines": lines,
		"proactive": pro.Status(),
		"vision":    vis.Snapshot(),
	})
}

// handleGetMem returns the full notebook for editing.
func handleGetMem(w http.ResponseWriter, _ *http.Request) {
	names, profile, pending := mem.Snapshot()
	writeJSON(w, map[string]any{"names": names, "sections": profile, "pending": pending})
}

// handlePostMem saves an edited notebook (caps enforced, unknown keys dropped).
func handlePostMem(w http.ResponseWriter, r *http.Request) {
	var in map[string][]string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	n := mem.SaveNotebook(in)
	writeJSON(w, map[string]any{"ok": true, "facts": n})
}

func handleClear(w http.ResponseWriter, _ *http.Request) {
	mem.Clear()
	writeJSON(w, map[string]any{"ok": true, "msg": "notebook and transcript wiped"})
}

func handleClearHistory(w http.ResponseWriter, _ *http.Request) {
	mem.ClearHistory()
	writeJSON(w, map[string]any{"ok": true, "msg": "transcript wiped (notebook kept)"})
}

func handleHistory(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 || n > 500 {
		n = 100
	}
	writeJSON(w, map[string]any{"exchanges": mem.tailHistory(n)})
}

func handleBackup(w http.ResponseWriter, _ *http.Request) {
	b := mem.Backup()
	w.Header().Set("Content-Disposition", `attachment; filename="vector-memory-backup-`+time.Now().Format("2006-01-02")+`.json"`)
	writeJSON(w, b)
}

func handleRestore(w http.ResponseWriter, r *http.Request) {
	var b bundle
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&b); err != nil {
		http.Error(w, "bad backup file: "+err.Error(), http.StatusBadRequest)
		return
	}
	facts, lines, err := mem.Restore(b.Profile, b.History)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "facts": facts, "exchanges": lines})
}

func handleFire(w http.ResponseWriter, _ *http.Request) {
	if err := pro.Fire(); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "msg": "question asked + ears opened"})
}

// handlePeek makes Vector take one look NOW and returns what he saw.
func handlePeek(w http.ResponseWriter, _ *http.Request) {
	sc, err := vis.Peek()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "scene": sc})
}

func handleGameStart(w http.ResponseWriter, _ *http.Request) {
	if err := StartHideSeek(); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "msg": "hide-and-seek started - he is counting"})
}

func handleGameStop(w http.ResponseWriter, _ *http.Request) {
	StopGame()
	writeJSON(w, map[string]any{"ok": true, "msg": "game stopped, wheels off, control released"})
}

func handleGameStatus(w http.ResponseWriter, _ *http.Request) {
	running, status := hs.Snapshot()
	writeJSON(w, map[string]any{"running": running, "status": status})
}

// handleAction runs one body stunt by id (explore, arms, dance, spin...).
func handleAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for i := range bodyActions {
		if bodyActions[i].ID != id {
			continue
		}
		if hsBusy() || faceBusy() {
			http.Error(w, "a game or face lesson is running - stop it first", http.StatusConflict)
			return
		}
		if err := StartAction(&bodyActions[i], pickLine(bodyActions[i].intros), true); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "msg": id + " started - he announces it himself"})
		return
	}
	http.Error(w, "unknown action", http.StatusNotFound)
}

func handleActionStop(w http.ResponseWriter, _ *http.Request) {
	if !StopAction() {
		writeJSON(w, map[string]any{"ok": true, "msg": "nothing was running"})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "msg": "stunt stopped - wheels off, control released"})
}

func adminMux() *http.ServeMux {
	mux := http.NewServeMux()
	// The page itself is public (no secrets in static HTML); it shows a token
	// prompt on the first 401 from the API. All data endpoints are guarded.
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(adminHTML))
	})
	mux.HandleFunc("GET /api/status", adminGuard(handleStatus))
	mux.HandleFunc("GET /api/memories", adminGuard(handleGetMem))
	mux.HandleFunc("POST /api/memories", adminGuard(handlePostMem))
	mux.HandleFunc("POST /api/clear", adminGuard(handleClear))
	mux.HandleFunc("POST /api/clear-history", adminGuard(handleClearHistory))
	mux.HandleFunc("GET /api/history", adminGuard(handleHistory))
	mux.HandleFunc("GET /api/backup", adminGuard(handleBackup))
	mux.HandleFunc("POST /api/restore", adminGuard(handleRestore))
	mux.HandleFunc("POST /api/proactive-fire", adminGuard(handleFire))
	mux.HandleFunc("GET /api/vision", adminGuard(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, vis.Snapshot())
	}))
	mux.HandleFunc("POST /api/vision-peek", adminGuard(handlePeek))
	mux.HandleFunc("GET /api/game", adminGuard(handleGameStatus))
	// GET variants: wire-pod custom intents run bare wget, which speaks GET.
	// (A GET that starts a game is uncouth; this is a LAN toy robot. Proven
	// failure mode otherwise: intent wget silently received the HTML page.)
	mux.HandleFunc("GET /api/game/hide-seek", adminGuard(handleGameStart))
	mux.HandleFunc("GET /api/game/stop", adminGuard(handleGameStop))
	mux.HandleFunc("POST /api/game/hide-seek", adminGuard(handleGameStart))
	mux.HandleFunc("POST /api/game/stop", adminGuard(handleGameStop))
	// Body stunts (Dad test buttons for the same verbs Maya can say).
	mux.HandleFunc("GET /api/action/stop", adminGuard(handleActionStop))
	mux.HandleFunc("POST /api/action/stop", adminGuard(handleActionStop))
	mux.HandleFunc("GET /api/action/{id}", adminGuard(handleAction))
	mux.HandleFunc("POST /api/action/{id}", adminGuard(handleAction))
	mux.HandleFunc("GET /api/battery", adminGuard(func(w http.ResponseWriter, _ *http.Request) {
		b, err := readBattery()
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, b)
	}))
	mux.HandleFunc("GET /api/faces", adminGuard(func(w http.ResponseWriter, _ *http.Request) {
		stored, err := listFaces()
		snap := faces.Snapshot()
		snap["stored"] = stored
		snap["stored_err"] = errText(err)
		writeJSON(w, snap)
	}))
	mux.HandleFunc("POST /api/faces/learn", adminGuard(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&in)
		if err := faces.Start(in.Name); err != nil {
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{"ok": false, "msg": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true,
			"msg": "learning " + in.Name + " - have them stand still in front of Vector (~30-50 cm)"})
	}))
	return mux
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// The console is a single self-contained page: no CDN, no build step,
// nothing leaves the LAN.
const adminHTML = `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Vector - Memory Console</title>
<style>
 :root { --bg:#10141a; --card:#1a212b; --line:#2b3543; --tx:#d7dee8; --dim:#8494a7;
         --acc:#5bc0de; --good:#6cc070; --warn:#e0a458; --bad:#d97373; }
 * { box-sizing:border-box; }
 body { margin:0; background:var(--bg); color:var(--tx);
        font:14px/1.45 system-ui,sans-serif; }
 header { display:flex; align-items:center; gap:12px; padding:14px 20px;
          border-bottom:1px solid var(--line); flex-wrap:wrap; }
 h1 { font-size:17px; margin:0; }
 .dot { width:9px; height:9px; border-radius:50%; background:var(--good); display:inline-block; }
 #stat { color:var(--dim); font-size:12.5px; margin-left:auto; text-align:right; }
 main { max-width:1000px; margin:0 auto; padding:18px; }
 .card { background:var(--card); border:1px solid var(--line); border-radius:10px;
         padding:14px 16px; margin-bottom:16px; }
 .card h2 { font-size:13px; text-transform:uppercase; letter-spacing:.06em;
            color:var(--dim); margin:0 0 10px; }
 .sec { margin-bottom:10px; }
 .sec label { display:flex; justify-content:space-between; font-size:12.5px;
              color:var(--acc); margin-bottom:3px; }
 textarea { width:100%; background:#0d1117; color:var(--tx); border:1px solid var(--line);
            border-radius:6px; padding:8px; font:13px/1.5 ui-monospace,monospace;
            resize:vertical; min-height:40px; }
 .bar { display:flex; gap:8px; flex-wrap:wrap; align-items:center; }
 button { background:#243040; color:var(--tx); border:1px solid var(--line);
          border-radius:6px; padding:7px 13px; font-size:13px; cursor:pointer; }
 button:hover { border-color:var(--acc); }
 button.bad { color:var(--bad); }
 #toast { position:fixed; right:16px; bottom:16px; background:#22303f; padding:10px 14px;
          border-radius:8px; border:1px solid var(--acc); display:none; max-width:70vw; }
 #tokbar { display:none; }
 #tokbar input { background:#0d1117; color:var(--tx); border:1px solid var(--line);
                 border-radius:6px; padding:7px; width:320px; }
 .entry { border-bottom:1px dashed var(--line); padding:6px 0; }
 .entry .when { color:var(--dim); font-size:11.5px; }
 .entry .her { color:var(--acc); } .entry .bot { color:var(--good); }
 .muted { color:var(--dim); font-size:12.5px; }
</style></head><body>
<header>
  <span class="dot" id="dot"></span><h1>Vector &mdash; Memory Console</h1>
  <div id="stat">loading&hellip;</div>
</header>
<main>
 <div class="card" id="tokbar"><div class="bar">
   <input id="tok" type="password" placeholder="admin token">
   <button onclick="saveTok()">Unlock</button>
 </div></div>

 <div class="card">
  <h2>Battery</h2>
  <div class="bar">
    <button onclick="checkBattery()">&#128267; Check battery</button>
    <span class="muted" id="batt">press to read his cell</span>
  </div>
  <p class="muted">While docked and charging, the firmware's own percent is
  meaningless (it once read 2% at 4.35V). Trust the voltage estimate.</p>
 </div>

 <div class="card">
  <h2>Notebook &mdash; what he knows about her (one fact per line)</h2>
  <div id="secs"><span class="muted">loading&hellip;</span></div>
  <div class="bar" style="margin-top:8px">
    <button onclick="saveMem()">Save notebook</button>
    <button onclick="loadAll()">Reload</button>
  </div>
 </div>

 <div class="card">
  <h2>Backup &amp; restore</h2>
  <div class="bar">
    <button onclick="backup()">&#11015; Download backup</button>
    <input type="file" id="file" accept=".json" style="display:none" onchange="restore(this)">
    <button onclick="document.getElementById('file').click()">&#11014; Restore from file</button>
  </div>
  <p class="muted">One JSON file: curated notebook + full raw transcript. Restore replaces everything.</p>
 </div>

 <div class="card">
  <h2>Proactive</h2>
  <div class="bar">
    <button onclick="fire()">&#128226; Ask her something NOW</button>
    <span class="muted" id="pro"></span>
  </div>
 </div>

 <div class="card">
  <h2>Eyes &amp; Games</h2>
  <div class="bar">
    <button onclick="peek()">&#128065; Take a look NOW</button>
    <button onclick="startSeek()">&#129351; Play hide-and-seek</button>
    <button class="bad" onclick="stopGame()">Stop game</button>
  </div>
  <div class="bar">
    <button onclick="stunt('explore')">&#128640; Explore</button>
    <button onclick="stunt('arms')">&#9997;&#65039; Lift arms</button>
    <button onclick="stunt('high_five')">&#128400; High five</button>
    <button onclick="stunt('dance')">&#128378; Dance</button>
    <button onclick="stunt('spin')">&#127744; Spin</button>
    <button class="bad" onclick="stopStunt()">Stop stunt</button>
  </div>
  <p class="muted" id="vis">eyes: &hellip;</p>
  <p class="muted" id="game">game: idle</p>
 </div>

 <div class="card">
  <h2>Faces &mdash; teach him who is who</h2>
  <div class="bar">
    <input id="facename" placeholder="name, e.g. Maya" style="max-width:180px"
           onkeydown="if(event.key==='Enter')learnFace()">
    <button onclick="learnFace()">&#129497; Learn this face</button>
    <button onclick="loadFaces()">Refresh</button>
  </div>
  <p class="muted" id="faces">faces: &hellip;</p>
  <p class="muted">Click, then have the person stand 30-50 cm in front of him, face lit,
  holding still. He turns around looking for them, then celebrates with the name.
  Works right in front of the robot &mdash; his little camera sits low, faces at
  camera height enroll best (kids: kneeling down works great).</p>
 </div>

 <div class="card">
  <h2>Raw transcript (his diary)</h2>
  <div class="bar" style="margin-bottom:8px">
    <button onclick="loadHist(50)">Show last 50</button>
    <button onclick="loadHist(200)">last 200</button>
    <button class="bad" onclick="clearHist()">Wipe transcript</button>
    <button class="bad" onclick="clearAll()">WIPE EVERYTHING</button>
  </div>
  <div id="hist"></div>
 </div>
</main>
<div id="toast"></div>
<script>
var token = localStorage.getItem('vadm') || '';
function toast(m, bad) { var t = document.getElementById('toast');
  t.textContent = m; t.style.borderColor = bad ? '#d97373' : '#5bc0de';
  t.style.display = 'block'; setTimeout(function(){ t.style.display = 'none'; }, 5000); }
function req(path, opt) {
  opt = opt || {}; opt.headers = opt.headers || {};
  opt.headers['X-Admin-Token'] = token;
  return fetch(path, opt).then(function (r) {
    if (r.status === 401) { document.getElementById('tokbar').style.display = 'block';
      document.getElementById('secs').innerHTML =
        '<span class="muted">&#128274; locked - paste the admin token above and press Unlock.</span>';
      throw new Error('unauthorized'); }
    if (!r.ok) { return r.text().then(function (t) { throw new Error(t); }); }
    return r.json();
  });
}
function saveTok() { token = document.getElementById('tok').value.trim();
  localStorage.setItem('vadm', token);
  document.getElementById('tokbar').style.display = 'none';
  document.getElementById('secs').innerHTML = '<span class="muted">loading&hellip;</span>';
  loadAll(); }
function esc(s) { return String(s).replace(/[&<>"]/g, function (c) {
  return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]; }); }
var sectionDefs = [];
function loadAll() {
  // sequential on purpose: the notebook render needs sectionDefs from /api/status
  req('/api/status').then(function (s) {
    var names = (s.names && s.names.length) ? s.names.join(', ') : 'no faces enrolled';
    var lc = s.last_consolidation && s.last_consolidation.slice(0, 16).replace('T', ' ');
    document.getElementById('stat').innerHTML =
      esc(s.facts) + ' facts &middot; ' + (s.history_lines || 0) + ' exchanges (' +
      Math.round((s.history_bytes || 0) / 1024) + ' KB) &middot; faces: ' + esc(names) +
      '<br>last consolidation: ' + esc(lc || 'never') + ' &middot; unfiled: ' + esc(s.pending);
    var p = s.proactive || {};
    document.getElementById('pro').textContent =
      (p.enabled ? 'active' : 'muted') + ' · window ' + (p.window || '?') +
      ' · last asked: ' + (p.last_fire ? new Date(p.last_fire).toLocaleTimeString() : 'never') +
      ' · today ' + (p.day_count || 0) + '/' + (p.max_per_day || 0);
    var v = s.vision || {};
    document.getElementById('vis').textContent =
      'eyes: ' + (v.enabled ? 'on' : 'off (set VISION=true)') +
      (v.last && v.last.summary ? ' · last glance: ' + v.last.summary : ' · no glance yet');
    sectionDefs = s.sections || [];
    document.getElementById('dot').style.background = '#6cc070';
    return req('/api/memories');
  }).then(function (m) {
    var host = document.getElementById('secs'); host.innerHTML = '';
    sectionDefs.forEach(function (sd) {
      var facts = m.sections[sd.key] || [];
      var div = document.createElement('div'); div.className = 'sec';
      var id = 'ta_' + sd.key;
      div.innerHTML = '<label><span>' + esc(sd.label) + '</span><span>' +
        facts.length + '/' + sd.cap + '</span></label>';
      var ta = document.createElement('textarea'); ta.id = id;
      ta.rows = Math.max(2, Math.min(8, facts.length + 1));
      ta.value = facts.join('\n');
      div.appendChild(ta); host.appendChild(div);
    });
  }).catch(function (e) {
    document.getElementById('dot').style.background = '#d97373';
    if (String(e.message) !== 'unauthorized') {
      document.getElementById('secs').innerHTML = '<span class="muted">load failed: ' + esc(e.message) + '</span>';
    }
  });
}
function saveMem() {
  var out = {};
  sectionDefs.forEach(function (sd) {
    out[sd.key] = document.getElementById('ta_' + sd.key).value
      .split('\n').map(function (l) { return l.trim(); })
      .filter(function (l) { return l.length > 0; });
  });
  req('/api/memories', { method: 'POST', body: JSON.stringify(out) })
    .then(function (r) { toast('saved: ' + r.facts + ' facts'); loadAll(); })
    .catch(function (e) { toast('save failed: ' + e.message, 1); });
}
function backup() {
  window.location = '/api/backup?token=' + encodeURIComponent(token);
}
function restore(inp) {
  var f = inp.files[0]; if (!f) return;
  f.text().then(function (txt) {
    if (!confirm('Restore replaces the current notebook AND transcript with "' + f.name + '". OK?')) return;
    req('/api/restore', { method: 'POST', body: txt })
      .then(function (r) { toast('restored: ' + r.facts + ' facts, ' + r.exchanges + ' exchanges'); loadAll(); })
      .catch(function (e) { toast('restore failed: ' + e.message, 1); });
  });
  inp.value = '';
}
function fire() {
  toast('generating question...');
  req('/api/proactive-fire', { method: 'POST' })
    .then(function () { toast('done - he asked and opened his ears'); })
    .catch(function (e) { toast('fire failed: ' + e.message, 1); });
}
function peek() {
  toast('taking a look...');
  req('/api/vision-peek', { method: 'POST' })
    .then(function (r) {
      toast('he sees: ' + (r.scene.summary || '(nothing understood)'));
      return req('/api/vision');
    })
    .then(function (v) {
      document.getElementById('vis').textContent = 'eyes: ' + (v.enabled ? 'on' : 'off') +
        (v.last && v.last.summary ? ' · last glance: ' + v.last.summary : '');
    })
    .catch(function (e) { toast('peek failed: ' + e.message, 1); });
}
function startSeek() {
  if (!confirm('Start hide-and-seek? He will take control, count, and roam slowly while searching.')) return;
  req('/api/game/hide-seek', { method: 'POST' })
    .then(function () { toast('hide-and-seek started - he is counting to fifteen'); pollGame(); })
    .catch(function (e) { toast('game failed: ' + e.message, 1); });
}
function stopGame() {
  req('/api/game/stop', { method: 'POST' })
    .then(function (r) { toast(r.msg); pollGame(); })
    .catch(function (e) { toast('stop failed: ' + e.message, 1); });
}
function stunt(id) {
  req('/api/action/' + id, { method: 'POST' })
    .then(function (r) { toast(r.msg); })
    .catch(function (e) { toast('stunt failed: ' + e.message, 1); });
}
function stopStunt() {
  req('/api/action/stop', { method: 'POST' })
    .then(function (r) { toast(r.msg); })
    .catch(function (e) { toast('stop failed: ' + e.message, 1); });
}
function pollGame() {
  req('/api/game').then(function (g) {
    document.getElementById('game').textContent = 'game: ' + (g.running ? g.status : 'idle');
  }).catch(function () {});
}
setInterval(pollGame, 8000);
function learnFace() {
  var n = document.getElementById('facename').value.trim();
  if (!n) { toast('type a name first', 1); return; }
  if (!confirm('Teach Vector the face of "' + n + '"?\n\nHe will turn around hunting for a face.\nHave the person stand 30-50 cm in front of him, well lit, holding still.')) return;
  req('/api/faces/learn', { method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name: n }) })
    .then(function (r) { toast(r.msg); pollFaces(); })
    .catch(function (e) { toast('face learning failed: ' + (e.message || e), 1); });
}
function pollFaces() {
  req('/api/faces').then(function (f) {
    var known = 'none yet';
    try { var a = JSON.parse(f.stored || '[]');
      if (a.length) known = a.map(function (x) { return x.name || ('#' + x.face_id); }).join(', ');
    } catch (e) {}
    var line = 'faces he knows: ' + known;
    if (f.busy) line += '  ·  LEARNING NOW: ' + f.status;
    else if (f.last_error) line += '  ·  last try: ' + f.last_error;
    else if (f.status) line += '  ·  last: ' + f.status;
    document.getElementById('faces').textContent = line;
  }).catch(function () {});
}
setInterval(pollFaces, 4000);
function checkBattery() {
  req('/api/battery').then(function (b) {
    var s = 'voltage ~' + b.estimate_pct + '% (' + b.volts.toFixed(2) + 'V)' +
      (b.charging && b.on_dock
        ? ' · firmware says ' + b.level + '% - ignore, it cannot gauge while charging'
        : ' · firmware says ' + b.level + '%') +
      (b.on_dock ? ' · on dock' : '') + (b.charging ? ' · charging' : '') +
      ' · ' + b.note;
    document.getElementById('batt').textContent = s;
  }).catch(function (e) { toast('battery read failed: ' + (e.message || e), 1); });
}
function clearHist() {
  if (!confirm('Wipe the raw transcript? The notebook (what he "knows") is kept.')) return;
  req('/api/clear-history', { method: 'POST' })
    .then(function (r) { toast(r.msg); loadAll(); document.getElementById('hist').innerHTML = ''; });
}
function clearAll() {
  if (!confirm('Really wipe EVERYTHING? He will forget her completely.')) return;
  if (!confirm('Last chance - download a backup first? (Cancel = go back)')) return;
  req('/api/clear', { method: 'POST' })
    .then(function (r) { toast(r.msg); loadAll(); document.getElementById('hist').innerHTML = ''; });
}
function loadHist(n) {
  req('/api/history?n=' + n).then(function (h) {
    var host = document.getElementById('hist'); host.innerHTML = '';
    var es = h.exchanges || [];
    if (!es.length) { host.innerHTML = '<span class="muted">empty</span>'; return; }
    es.slice().reverse().forEach(function (e) {
      var d = document.createElement('div'); d.className = 'entry';
      d.innerHTML = '<div class="when">' + (e.t ? new Date(e.t).toLocaleString() : '') + '</div>' +
        '<div class="her">her: ' + esc(e.user) + '</div><div class="bot">him: ' + esc(e.bot) + '</div>';
      host.appendChild(d);
    });
  });
}
loadAll();
</script></body></html>`
