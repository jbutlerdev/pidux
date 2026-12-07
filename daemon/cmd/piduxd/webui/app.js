// pidux webui — vanilla JS, no dependencies.
(() => {
const $ = (s) => document.querySelector(s);
const token = new URLSearchParams(location.search).get('token')
  || localStorage.getItem('pidux-token');
if (!/token=/.test(location.search) && !localStorage.getItem('pidux-token')) {
  const t = prompt('pidux token:');
  if (t) localStorage.setItem('pidux-token', t);
  location.reload();
  return;
}
localStorage.setItem('pidux-token', token);
const H = { Authorization: 'Bearer ' + token };

let sessions = [];
let showArchived = false;
let current = null;      // session id
let oldestRowid = 0;     // pagination cursor
let streamEl = null;     // live streaming bubble

async function api(path, opts = {}) {
  const r = await fetch(path, { ...opts, headers: { ...H, 'Content-Type': 'application/json', ...(opts.headers||{}) } });
  if (!r.ok) throw new Error((await r.json().catch(()=>({}))).error || r.statusText);
  return r.json();
}

// ---------- session list ----------
function fmtTime(iso) {
  const d = new Date(iso), now = new Date();
  return d.toDateString() === now.toDateString()
    ? d.toLocaleTimeString([], {hour:'2-digit',minute:'2-digit'})
    : d.toLocaleDateString([], {month:'short',day:'numeric'});
}
function renderSessions() {
  const ul = $('#sessions');
  ul.innerHTML = '';
  for (const s of sessions) {
    const li = document.createElement('li');
    if (s.id === current) li.classList.add('active');
    const live = s.status === 'running';
    li.innerHTML = `<div class="sess-title"><span class="dot ${live?'running':''}"></span>${esc(s.name || s.id.slice(0,8))}</div>
      <div class="sess-sub">${esc(s.cwd)} · ${s.message_count} msgs · ${fmtTime(s.last_active_at)} · ${s.mode}${s.model? ' · '+esc(s.model):''}</div>`;
    li.onclick = () => { openSession(s.id); document.body.classList.remove('sidebar-open'); };
    ul.appendChild(li);
  }
}
async function loadSessions() {
  sessions = await api('/api/sessions' + (showArchived ? '?archived=1' : ''));
  renderSessions();
}
function upsertSession(s) {
  const i = sessions.findIndex(x => x.id === s.id);
  if (i >= 0) sessions[i] = s; else sessions.unshift(s);
  renderSessions();
}

// ---------- chat ----------
function esc(t) { const d = document.createElement('div'); d.textContent = t ?? ''; return d.innerHTML; }
// entry/data arrive as raw JSON objects; tolerate strings from older daemons
function obj(v) { return typeof v === 'string' ? JSON.parse(v) : v; }
function textOf(msg) {
  const c = msg.content;
  if (typeof c === 'string') return c;
  if (!Array.isArray(c)) return '';
  return c.filter(b => b.type === 'text').map(b => b.text).join('\n').trim();
}
function appendEntry(entry) {
  const el = document.createElement('div');
  if (entry.type === 'message') {
    const m = entry.message || {};
    const role = m.role || 'unknown';
    if (role === 'system') return;
    el.className = 'msg ' + role;
    if (role === 'toolResult') {
      el.className = 'msg toolresult';
      const t = textOf(m);
      el.innerHTML = `<div class="meta">tool: ${esc(m.toolName||'')}</div>${esc(t.slice(0,600))}${t.length>600?'\n…':''}`;
      el.onclick = () => { el.textContent = `[${m.toolName}] ${t}`; };
    } else {
      el.innerHTML = `<div class="meta">${esc(role)}</div>${esc(textOf(m))}`;
    }
  } else if (entry.type === 'session_info') {
    el.className = 'msg custom'; el.textContent = 'renamed: ' + entry.name;
  } else if (entry.type === 'model_change') {
    el.className = 'msg custom'; el.textContent = 'model: ' + entry.modelId;
  } else return;
  el.dataset.entry = entry.id;
  const stream = $('#messages');
  if (streamEl && entry.type === 'message' && entry.message?.role === 'assistant') {
    streamEl.remove(); streamEl = null; // finalized version replaces live bubble
  }
  stream.appendChild(el);
  stream.scrollTop = stream.scrollHeight;
}
function renderMessages(msgs) {
  const stream = $('#messages');
  stream.innerHTML = '';
  streamEl = null;
  for (const m of msgs) appendEntry(obj(m.entry));
  if (!msgs.length) stream.innerHTML = '<p class="empty">No messages yet.</p>';
  stream.scrollTop = stream.scrollHeight;
}
async function loadOlder() {
  if (!current || !oldestRowid) return;
  const msgs = await api(`/api/sessions/${current}/messages?limit=100&before=${oldestRowid}`);
  if (!msgs.length) { $('#load-older')?.remove(); return; }
  const stream = $('#messages');
  const seen = new Set([...stream.children].map(c => c.dataset.entry));
  const frag = document.createDocumentFragment();
  for (const m of msgs) {
    if (seen.has(m.entry_id)) continue;
    const entry = obj(m.entry);
    const el = document.createElement('div');
    if (entry.type === 'message') {
      const role = entry.message?.role;
      if (role === 'system') continue;
      el.className = 'msg ' + (role === 'toolResult' ? 'toolresult' : role);
      el.innerHTML = `<div class="meta">${esc(role === 'toolResult' ? 'tool: '+(entry.message.toolName||'') : role)}</div>${esc(textOf(entry.message))}`;
    } else { el.className = 'msg custom'; el.textContent = entry.type; }
    el.dataset.entry = entry.id;
    frag.appendChild(el);
  }
  $('#load-older').after(frag);
  oldestRowid = msgs[0].rowid;
}
async function openSession(id) {
  current = id;
  const s = sessions.find(x => x.id === id);
  $('#chat-title').textContent = (s?.name || id.slice(0,8)) + '  ·  ' + (s?.cwd || '');
  $('#status-text').textContent = s?.status || '';
  const msgs = await api(`/api/sessions/${id}/messages?limit=100`);
  oldestRowid = msgs.length ? msgs[0].rowid : 0;
  renderMessages(msgs);
  const older = document.createElement('button');
  older.id = 'load-older'; older.textContent = 'Load older'; older.className = 'secondary';
  older.onclick = loadOlder;
  $('#messages').prepend(older);
  renderSessions();
}

// ---------- realtime ----------
let ws;
function connect() {
  ws = new WebSocket(`${location.protocol==='https:'?'wss':'ws'}://${location.host}/ws?token=${encodeURIComponent(token)}`);
  ws.onmessage = (e) => {
    const ev = JSON.parse(e.data);
    // server data-frame keepalive (proxies ignore ws control frames) — answer
    // so the daemon sees inbound activity and keeps the socket open
    if (ev.type === 'ping') { try { ws.send('{"type":"pong"}'); } catch (ignored) {} return; }
    if (ev.session_id && ev.session_id !== current) {
      if (ev.type === 'agent_settled' || ev.type === 'message') loadSessions();
      return;
    }
    switch (ev.type) {
      case 'message': appendEntry(obj(ev.data)); loadSessions(); break;
      case 'delta':
        if (!streamEl) {
          streamEl = document.createElement('div');
          streamEl.className = 'msg assistant streaming';
          streamEl.innerHTML = '<div class="meta">assistant</div>';
          $('#messages').appendChild(streamEl);
        }
        streamEl.appendChild(document.createTextNode(ev.data.text));
        $('#messages').scrollTop = $('#messages').scrollHeight;
        break;
      case 'status': {
        const s = sessions.find(x => x.id === ev.session_id);
        if (s) { s.status = ev.data.status; renderSessions(); }
        if (ev.session_id === current) $('#status-text').textContent = ev.data.status;
        break; }
      case 'session': upsertSession(obj(ev.data)); break;
      case 'user_prompt': break; // user message arrives via `message` entry
      case 'agent_settled': loadSessions(); break;
    }
  };
  ws.onclose = () => setTimeout(connect, 1500);
}

// ---------- composer ----------
$('#send').onclick = send;
$('#prompt').addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); send(); }
});
async function send() {
  const ta = $('#prompt');
  const text = ta.value.trim();
  if (!text || !current) return;
  ta.value = '';
  try { await api(`/api/sessions/${current}/prompt`, { method: 'POST', body: JSON.stringify({ text }) }); }
  catch (e) { alert('Send failed: ' + e.message); }
}
$('#abort').onclick = () => current && api(`/api/sessions/${current}/abort`, { method: 'POST' }).catch(e => alert(e.message));

// ---------- new session dialog ----------
const dlg = $('#new-dialog');
$('#new-session').onclick = () => dlg.showModal();
$('#nd-mkdir').onclick = () => { $('#nd-newdir').hidden = false; $('#nd-newdir').focus(); };
$('#nd-go').onclick = async (e) => {
  e.preventDefault();
  try {
    let cwd = $('#nd-cwd').value.trim();
    const nd = $('#nd-newdir').value.trim();
    if (nd) { const r = await api('/api/dirs', { method: 'POST', body: JSON.stringify({ path: (cwd || '~') + '/' + nd }) }); cwd = r.path; }
    if (!cwd) { alert('directory required'); return; }
    const body = { cwd,
      name: $('#nd-name').value.trim() || undefined,
      model: $('#nd-model').value.trim() || undefined,
      prompt: $('#nd-prompt').value.trim() || undefined };
    const s = await api('/api/sessions', { method: 'POST', body: JSON.stringify(body) });
    dlg.close();
    upsertSession(s);
    openSession(s.id);
  } catch (err) { alert('Create failed: ' + err.message); }
};

loadSessions();
connect();
$('#menu-toggle').onclick = () => document.body.classList.toggle('sidebar-open');

$('#arch-toggle').onclick = () => {
  showArchived = !showArchived;
  $('#arch-toggle').style.background = showArchived ? 'var(--accent)' : '';
  loadSessions();
};
$('#archive').onclick = async () => {
  if (!current) return;
  const s = sessions.find(x => x.id === current);
  const to = !(s && s.archived);
  try {
    const updated = await api(`/api/sessions/${current}/archive`, { method: 'POST', body: JSON.stringify({ archived: to }) });
    upsertSession(updated);
    if (to) { current = null; $('#messages').innerHTML = '<p class="empty">Archived.</p>'; $('#chat-title').textContent = 'Select a session'; }
    loadSessions();
  } catch (e) { alert('Archive failed: ' + e.message); }
};

// ---------- rename / generate name ----------
$('#rename').onclick = async () => {
  if (!current) return;
  const name = prompt('Session name:');
  if (!name || !name.trim()) return;
  try { const s = await api(`/api/sessions/${current}/name`, { method: 'POST', body: JSON.stringify({ name: name.trim() }) }); upsertSession(s); }
  catch (e) { alert('Rename failed: ' + e.message); }
};
$('#gen-name').onclick = async () => {
  if (!current) return;
  const btn = $('#gen-name'); btn.disabled = true; btn.textContent = '…';
  try { const s = await api(`/api/sessions/${current}/name`, { method: 'POST', body: JSON.stringify({ generate: true }) }); upsertSession(s); }
  catch (e) { alert('Generation failed: ' + e.message); }
  finally { btn.disabled = false; btn.textContent = '✨'; }
};
})();
