'use strict';
// FastVideo Sender interface: polls /api/state once a second, pictures from /api/previews.
const $ = (s, r = document) => r.querySelector(s);
let state = null;
let editing = null; // tile index, or 'recv'

async function api(method, path, body) {
  const r = await fetch(path, { method, headers: body ? { 'Content-Type': 'application/json' } : {}, body: body ? JSON.stringify(body) : undefined });
  if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
  return r.headers.get('Content-Type')?.includes('json') ? r.json() : null;
}

function el(tag, cls, text) { const e = document.createElement(tag); if (cls) e.className = cls; if (text != null) e.textContent = text; return e; }
const esc = s => String(s).replace(/[&<>"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]));
const codecName = c => c === 'hevc' ? 'H.265' : 'H.264';
const backendName = { h264_nvenc: 'NVIDIA NVENC', hevc_nvenc: 'NVIDIA NVENC', h264_qsv: 'Intel QSV', hevc_qsv: 'Intel QSV', libopenh264: 'Software (OpenH264)', libkvazaar: 'Software (Kvazaar)' };
const decoderLabel = { cuda: 'NVIDIA NVDEC', d3d11va: 'Direct3D 11', qsv: 'Intel QSV', software: 'Software' };
function rate(n, d) { if (!n || !d) return ''; const r = n / d; return Number.isInteger(r) ? String(r) : r.toFixed(2); }
// 1080i50: the rate counts frames, the label counts fields.
const format = m => `${m.height}${m.interlaced ? 'i' : 'p'}${rate(m.rate_n * (m.interlaced ? 2 : 1), m.rate_d)}`;
const num = (v, digits = 0) => Number(v || 0).toLocaleString('de-CH', { minimumFractionDigits: digits, maximumFractionDigits: digits });
function bytes(b) { return b >= 1e9 ? `${num(b / 1e9, 2)} GB` : `${num(b / 1e6, 1)} MB`; }
const gib = b => num(b / 2 ** 30, 1);
function duration(since) {
  if (!since) return '–';
  const s = Math.max(0, Math.floor(Date.now() / 1000 - since));
  return `${Math.floor(s / 3600)}:${String(Math.floor(s / 60) % 60).padStart(2, '0')}:${String(s % 60).padStart(2, '0')}`;
}
function sourceLabel(src) {
  if (src === 'chart') return `Test chart ${state?.chart_format || ''}`.trim();
  if (src.startsWith('omt:')) return `OMT · ${src.slice(4)}`;
  if (src.startsWith('ndi:')) return `NDI · ${src.slice(4)}`;
  const port = Number(src.split(':')[1]);
  const dev = (state?.sdi || []).find(d => d.port === port);
  return `SDI ${port}` + (dev ? ` · ${dev.name}` : '');
}

// ---- sound choices ----
// receiving tile (0.2.8): what goes to the output; the level bars still show every received channel
const recvSoundChoices = [
  ['', [['all', 'All received channels']]],
  ['One stereo group', Array.from({ length: 8 }, (_, k) => [`pair${k + 1}`, `Group ${k + 1} · channels ${2 * k + 1}+${2 * k + 2}`])],
  ['One channel, left and right', Array.from({ length: 16 }, (_, k) => [`mono${k + 1}`, `Channel ${k + 1} on both`])],
];
function recvSoundLabel(s) { for (const [, list] of recvSoundChoices) for (const [v, label] of list) if (v === s) return label; return s; }
function recvSent(s) {
  let m;
  if ((m = /^pair(\d+)$/.exec(s || ''))) return new Set([2 * m[1] - 1, 2 * m[1]]);
  if ((m = /^mono(\d+)$/.exec(s || ''))) return new Set([Number(m[1])]);
  return new Set();
}
{
  const select = $('#recvSoundSelect');
  for (const [group, list] of recvSoundChoices) {
    const box = group ? select.appendChild(Object.assign(document.createElement('optgroup'), { label: group })) : select;
    for (const [v, label] of list) box.appendChild(new Option(label, v));
  }
}
const soundChoices = [
  ['All channels', [['all8', 'All 8 channels (4 stereo tracks)'], ['all16', 'All 16 channels (8 stereo tracks)']]],
  ['One stereo pair', [['pair1', 'Pair 1+2'], ['pair2', 'Pair 3+4'], ['pair3', 'Pair 5+6'], ['pair4', 'Pair 7+8']]],
  ['One channel, left and right', [1, 2, 3, 4, 5, 6, 7, 8].map(n => [`mono${n}`, `Channel ${n} on both`])],
  ['', [['none', 'No audio']]],
];
const soundTracks = s => s === 'all16' ? 8 : s === 'all8' ? 4 : s === 'none' ? 0 : 1;
function soundLabel(s) { for (const [, list] of soundChoices) for (const [v, label] of list) if (v === s) return label; return s; }
{
  const select = $('#soundSelect');
  for (const [group, list] of soundChoices) {
    const box = group ? select.appendChild(Object.assign(document.createElement('optgroup'), { label: group })) : select;
    for (const [v, label] of list) box.appendChild(new Option(label, v));
  }
}

// ---- history lines (last 60 seconds) ----
const history = {};
function push(key, value) { const h = history[key] || (history[key] = Array(60).fill(null)); h.push(value); h.shift(); return h; }
const points = (values, max) => values.map((v, i) => v == null ? null : `${(i * 120 / 59).toFixed(1)},${(23 - Math.min(1, v / max) * 22).toFixed(1)}`).filter(Boolean).join(' ');
function polyline(values, max, cls) { return `<polyline class="${cls || ''}" points="${points(values, max)}"/>`; }

// ---- change what is there instead of building it anew every second (1.0.15, from the macOS version) ----
const patchBox = document.createElement('template');
function patch(box, html) {
  if (box.patched === html && box.firstChild) return;
  box.patched = html;
  patchBox.innerHTML = html;
  patchChildren(box, patchBox.content);
  patchBox.innerHTML = '';
}
function patchChildren(old, now) {
  const a = [...old.childNodes], b = [...now.childNodes];
  b.forEach((n, i) => {
    const o = a[i];
    if (!o) { old.append(n); return; }
    if (o.nodeName !== n.nodeName) { o.replaceWith(n); return; }
    if (n.nodeType !== 1) { if (o.data !== n.data) o.data = n.data; return; }
    for (const x of n.attributes) if (o.getAttribute(x.name) !== x.value) o.setAttribute(x.name, x.value);
    for (const x of [...o.attributes]) if (!n.hasAttribute(x.name)) o.removeAttribute(x.name);
    patchChildren(o, n);
  });
  for (const o of a.slice(b.length)) o.remove();
}
// The history line of a tile: only its points change. (Not with patch: a line on its own is no SVG in a template.)
function drawSpark(svg, values, max) {
  if (!svg.firstElementChild) svg.innerHTML = polyline(values, max);
  else svg.firstElementChild.setAttribute('points', points(values, max));
}
const sparkSvg = (lines, max) => `<svg class="spark" viewBox="0 0 120 24" preserveAspectRatio="none">${lines.map((l, i) => polyline(l, max, i ? 'second' : '')).join('')}</svg>`;
const peak = (floor, ...lists) => Math.max(floor, ...lists.flat().filter(v => v != null));

// ---- system tile ----
const level = (v, warn = 70, high = 90) => v >= high ? 'high' : v >= warn ? 'warn' : '';
const bar = v => `<div class="bar"><i class="${level(v)}" style="width:${Math.max(0, Math.min(100, v)).toFixed(0)}%"></i></div>`;
const meter = (label, v) => v < 0 ? '' : `<div class="meter"><span>${label}</span>${bar(v)}<span>${num(v)} %</span></div>`;
const head = (name, detail) => `<div class="panelHead"><b>${name}</b><span title="${esc(detail)}">${esc(detail)}</span></div>`;

function renderSystem() {
  const s = state.sys;
  if (!s) return;
  patch($('#pCpu'), head('CPU', `${s.cpu_name} · ${s.threads} threads`)
    + `<div class="big">${num(s.cpu)} %<small>Sender ${num(s.app_cpu, 1)} %</small></div>` + bar(s.cpu)
    + sparkSvg([push('cpu', s.cpu), push('appcpu', s.app_cpu)], 100) + '<div class="line">solid: whole PC · dashed: Sender · 60 s</div>');

  // With several cards the one that does video work right now is shown, otherwise the first.
  const video = x => Math.max(x.enc, x.dec, 0);
  const g = (s.gpus || []).reduce((best, x) => !best || video(x) > video(best) + 5 ? x : best, null);
  if (!g) {
    patch($('#pGpu'), head('GPU', '') + '<div class="big">–</div><div class="line">no graphics card values</div>');
  } else {
    const vram = g.mem_total_mb > 0 ? 100 * g.mem_used_mb / g.mem_total_mb : -1;
    const win = g.source === 'windows';
    const foot = win ? (g.vendor === 0x8086 ? 'Windows counters · Intel counts Quick Sync mostly under video decode' : 'Windows counters')
      : `${g.temp >= 0 ? `${num(g.temp)} °C` : ''}${g.power_w >= 0 ? ` · ${num(g.power_w)} W` : ''}`;
    patch($('#pGpu'), head('GPU', g.name + (s.gpus.length > 1 ? ` (+${s.gpus.length - 1})` : ''))
      + meter('3D', g.util) + meter(win ? 'V. enc' : 'Encoder', g.enc) + meter(win ? 'V. dec' : 'Decoder', g.dec) + (win ? meter('Copy', g.copy) : '') + meter('VRAM', vram)
      + sparkSvg([push('genc', Math.max(0, g.enc)), push('gdec', Math.max(0, g.dec))], 100)
      + `<div class="line" title="${esc(foot)}">${esc(foot)}</div>`);
  }

  const mem = s.mem_total ? 100 * s.mem_used / s.mem_total : 0;
  patch($('#pMem'), head('RAM', `${gib(s.mem_total)} GB`)
    + `<div class="big">${gib(s.mem_used)} GB<small>${num(mem)} %</small></div>` + bar(mem)
    + sparkSvg([push('mem', mem)], 100) + `<div class="line">Sender ${num(s.app_mem / 2 ** 20)} MB (incl. media and window)</div>`);

  const sending = state.tiles.filter(t => t.config.on && t.srt?.state === 'connected');
  const srtOut = sending.reduce((a, t) => a + t.srt.mbps, 0);
  const srtIn = state.recv.on && state.recv.srt?.state === 'connected' ? state.recv.srt.mbps : 0;
  const nets = s.nets || [];
  const out = push('netout', nets.reduce((a, n) => a + n.out_mbps, 0));
  const inn = push('netin', nets.reduce((a, n) => a + n.in_mbps, 0));
  const max = peak(1, out, inn);
  const rows = nets.map(n => {
    const load = n.link_mbps ? 100 * Math.max(n.out_mbps, n.in_mbps) / n.link_mbps : 0;
    return `<tr><td title="${esc(n.adapter)}">${esc(n.name)}</td><td>${n.link_mbps >= 1000 ? `${num(n.link_mbps / 1000, n.link_mbps % 1000 ? 1 : 0)} G` : `${num(n.link_mbps)} M`}</td>`
      + `<td>${num(n.out_mbps, 1)}</td><td>${num(n.in_mbps, 1)}</td><td>${num(load, load < 10 ? 1 : 0)} %</td><td>${n.errors || n.discards ? '▲ ' : ''}${num(n.errors)} / ${num(n.discards)}</td></tr>`;
  }).join('');
  patch($('#pNet'), head('Network', `SRT out ${num(srtOut, 1)} Mbit/s (${sending.length}) · SRT in ${num(srtIn, 1)} Mbit/s`)
    + `<table class="nets"><tr><th>Adapter</th><th>Link</th><th>↑ Mbit/s</th><th>↓ Mbit/s</th><th>Load</th><th>Err / disc</th></tr>${rows || '<tr><td colspan="6">no physical adapter is up</td></tr>'}</table>`
    + sparkSvg([out, inn], max) + `<div class="line">solid: up · dashed: down · 60 s · top ${num(max, 1)} Mbit/s · errors since program start</div>`);
}

// ---- shared tile pieces ----
// facts: [label, value, wide]; the elements are kept, only their text changes.
function setFacts(box, facts) {
  if (box.children.length !== facts.length * 2) {
    box.innerHTML = '';
    for (const f of facts) { box.appendChild(el('span', '', f[0])); box.appendChild(el('span', f[2] ? 'wide' : '')); }
  }
  facts.forEach((f, i) => { const v = box.children[i * 2 + 1]; v.textContent = f[1]; v.title = f[1]; });
}
// kpis: [label, value, warning class, 'reset' = a double click sets it back to 0]
function setKpis(box, kpis) {
  if (box.children.length !== kpis.length) {
    box.innerHTML = '';
    for (let k = 0; k < kpis.length; k++) box.appendChild(el('div')).append(el('span'), el('b'));
  }
  kpis.forEach(([label, value, cls, reset], k) => {
    const d = box.children[k], [name, number] = d.children;
    d.className = `kpi ${cls || ''}${reset ? ' reset' : ''}`;
    d.title = reset ? 'Double-click: back to 0 (also by itself after 1 minute without a new one)' : '';
    const shown = (cls ? '▲ ' : '') + value;
    if (name.textContent !== label) name.textContent = label;
    if (number.textContent !== shown) number.textContent = shown;
  });
}

// ---- send tiles ----
const tiles = [];
function buildTiles() {
  const box = $('#tiles');
  for (let i = 0; i < 4; i++) {
    const t = el('section', 'tile');
    t.innerHTML = `<div class="tileHead"><div class="title"><div class="tRow"><h2></h2><span class="tileTally" hidden></span></div><span class="sub"></span></div><span class="badge off"></span><button class="icon" title="Settings">⚙</button></div>
      <div class="preview"><img alt="" hidden><div class="ph"></div></div>
      <div class="kpis"></div>
      <svg class="spark" viewBox="0 0 120 24" preserveAspectRatio="none"></svg>
      <div class="levels" title="Sound at the input: peak of each channel. Framed: sent by this tile."></div>
      <div class="facts two"></div>
      <div class="tileFoot"><span class="msg"></span><button class="primary">Start</button></div>`;
    $('.icon', t).onclick = () => openDialog(i);
    $('.kpis', t).ondblclick = async ev => {
      if (!ev.target.closest('.kpi.reset')) return;
      try { await api('POST', `/api/tiles/${i + 1}/reset-drops`, {}); await refresh(); }
      catch (e) { $('.msg', t).textContent = e.message; }
    };
    $('.tileFoot button', t).onclick = async ev => {
      const on = state.tiles[i].config.on;
      ev.target.disabled = true;
      try { await api('POST', `/api/tiles/${i + 1}/${on ? 'stop' : 'start'}`, {}); await refresh(); }
      catch (e) { $('.msg', t).textContent = e.message; }
      finally { ev.target.disabled = false; }
    };
    const img = $('img', t);
    img.onload = () => { img.hidden = false; $('.ph', t).hidden = true; };
    img.onerror = () => { img.hidden = true; $('.ph', t).hidden = false; };
    box.appendChild(t);
    tiles.push(t);
  }
}

function badge(t) {
  const s = t.srt, c = t.config;
  if (!c.on) return ['off', '■ Off'];
  if (t.error && !s) return ['bad', '! Error'];
  if (!s) return ['wait', '◌ Starting'];
  if (s.state === 'connected') return t.input && !t.input.signal ? ['wait', '● Connected · no input'] : ['on', '● Sending'];
  return ['wait', '◌ Calling…'];
}

// One bar per sound channel (-60..0 dBFS, red from -3); framed = in the set. The bars are kept, only heights change.
function setBars(box, lv, count, framed) {
  if (box.children.length !== count) {
    box.innerHTML = Array.from({ length: count }, (_, k) => `<div><i></i><span>${k + 1}</span></div>`).join('');
  }
  for (let k = 0; k < count; k++) {
    const d = box.children[k], db = Math.round(lv[k] ?? -100);
    d.className = framed.has(k + 1) ? 'sent' : '';
    d.title = `channel ${k + 1}: ${db <= -100 ? 'silent' : db + ' dBFS'}`;
    d.firstChild.className = db >= -3 ? 'high' : '';
    d.firstChild.style.height = `${Math.max(0, Math.min(100, (db + 60) / 60 * 100))}%`;
  }
}
// Sound levels at the pace of the preview pictures (they come with each picture). A bar falls back slowly
// (24 dB per second) like a peak meter, so it does not flicker. Without pictures: the status (once a second).
const fast = Array.from({ length: 5 }, () => ({ db: [], t: 0 })); // 0..3 send tiles, 4 receive tile
function takeFast(i, lv) {
  const f = fast[i], now = performance.now(), dt = f.t ? (now - f.t) / 1000 : 1;
  f.db = lv.map((v, k) => { const fall = (f.db[k] ?? -100) - 24 * dt; return v >= fall || fall < -60 ? v : fall; });
  f.t = now;
}
const levelsOf = (i, statusLevels) => performance.now() - fast[i].t < 1500 ? fast[i].db : statusLevels;
// one bar per input channel (-60..0 dBFS); the channels this tile sends are framed
function drawSendLevels(i) {
  const t = state.tiles[i], c = t.config, inp = t.input;
  const lv = levelsOf(i, (inp && inp.levels) || []);
  const sent = new Set();
  let m2;
  if (c.sound === 'all8' || c.sound === 'all16') for (let k = 1; k <= (c.sound === 'all16' ? 16 : 8); k++) sent.add(k);
  else if ((m2 = /^pair(\d)$/.exec(c.sound))) { sent.add(2 * m2[1] - 1); sent.add(2 * m2[1]); }
  else if ((m2 = /^mono(\d)$/.exec(c.sound))) sent.add(Number(m2[1]));
  setBars($('.levels', tiles[i]), lv, Math.max(8, lv.length), sent);
}

// The latency in use is the higher one of both sides: while connected the tile shows that one.
function latencyText(set, s) {
  const used = s && s.state === 'connected' ? s.latency_ms : 0;
  return used && used !== set ? `${num(used)} ms (set ${num(set)})` : `${num(set)} ms`;
}
function renderTile(i) {
  const t = state.tiles[i], c = t.config, box = tiles[i];
  const inp = t.input, m = t.media, s = t.srt, live = s && s.state === 'connected';
  $('h2', box).textContent = c.name || `Send ${i + 1}`;
  box.classList.toggle('live', c.on && !!live);
  const target = c.host ? `${c.host}:${c.port}` : 'no host set';
  $('.sub', box).textContent = `${sourceLabel(c.source)} → ${target}`;
  const [cls, text] = badge(t);
  const b = $('.badge', box); b.className = 'badge ' + cls; b.textContent = text;

  // time per picture against the time one picture lasts
  const budget = inp && inp.rate_n ? 1000 * inp.rate_d / inp.rate_n : 0;
  const share = m && budget ? 100 * m.encode_ms / budget : 0;
  const retransPct = s && s.sent ? 100 * s.retrans / s.sent : 0;
  setKpis($('.kpis', box), [
    ['Mbit/s', live ? num(s.mbps, 2) : '–'],
    ['RTT ms', live ? num(s.rtt_ms, s.rtt_ms < 10 ? 1 : 0) : '–', live && s.rtt_ms * 4 > (s.latency_ms || c.latency) ? 'warn' : ''],
    [budget ? `ms of ${num(budget)}` : 'ms/picture', m && m.encode_ms ? num(m.encode_ms, 1) : '–', level(share, 60, 85)],
    // Encoder: pictures this PC did not manage in time. Net: data given up by SRT or by the full send queue.
    [m && !m.settled && m.start_drops ? 'Start drops' : 'Encoder drops', m ? num(m.dropped) : '–', m && m.dropped ? 'warn' : ''],
    ['Net drops', s ? num(s.drops + s.overflow) : '–', s && s.drops + s.overflow ? 'high' : '', 'reset'],
  ]);
  const hist = push('tile' + i, c.on ? (live ? s.mbps : 0) : null);
  const nominal = (c.kbps * 1.12 + soundTracks(c.sound) * c.akbps * 1.2) / 1000; // transport rate the muxer fills up to
  drawSpark($('.spark', box), hist, peak(nominal * 1.3, hist));

  drawSendLevels(i);
  const res = c.resolution ? `${c.resolution}p` : 'as input';
  setFacts($('.facts', box), [
    ['Input', inp ? (inp.signal ? `${format(inp)} · ${num(inp.fps, 1)} fps` : 'no signal') : '–'],
    ['Output', m && m.out ? m.out : res],
    ['Codec', `${codecName(c.codec)} · ${c.cbr ? 'CBR' : 'VBR'} · ${keyframesText(c.keyframes)}`],
    ['Encoder', t.encoder ? backendName[t.encoder] || t.encoder : c.backend],
    ['Video', `${num(c.kbps)} kbit/s`],
    ['TS rate', c.cbr ? `${num(nominal, 2)} Mbit/s fixed` : 'variable'],
    ['Audio', c.sound === 'none' ? 'none' : `${soundLabel(c.sound).replace(/ \(.*/, '')} · ${soundTracks(c.sound)}×${c.akbps}k`],
    ['Frames', m ? num(m.frames) : '–'],
    ['Pipeline', m && m.path ? `${m.path.toUpperCase()} · prep ${num(m.prepare_ms, 1)} ms` : '–'],
    ['NVENC preset', !t.encoder || t.encoder.endsWith('_nvenc') ? c.preset || 'p4' : '–'],
    ['Stream ID', c.streamid || '–'],
    ['Latency', latencyText(c.latency, s) + (state.has_passphrase[i] ? ` · 🔒 AES-${(c.keylen || 16) * 8}` : '')],
    ['Connected', live ? duration(s.since) : '–'],
    ['Reconnects', s ? num(s.reconnects) : '–'],
    ['Sent', s ? bytes(s.bytes) : '–'],
    ['Packets', s ? num(s.sent) : '–'],
    ['Retrans', s ? `${num(s.retrans)} (${num(retransPct, 2)} %)` : '–'],
    ['Reported lost', s ? num(s.lost) : '–'],
    ['SRT drops', s ? num(s.drops) : '–'],
    ['Send buffer', live ? `${num(s.buf_ms)} ms` : '–'],
    ['Send limit', live ? `${num(s.max_mbps, 1)} Mbit/s` : '–'],
    ['Overflow', s ? num(s.overflow) : '–'],
  ]);
  $('.msg', box).textContent = c.on ? (t.error || (s && !live ? s.error : '') || keyWarning(c, s, live)) : '';
  $('.msg', box).title = $('.msg', box).textContent;
  const btn = $('.tileFoot button', box);
  btn.textContent = c.on ? 'Stop' : 'Start';
  btn.className = c.on ? 'stop' : 'primary';
  const ph = $('.ph', box);
  ph.textContent = !c.on && !t.preview ? 'Off' : (inp && !inp.signal ? 'No input signal' : 'Waiting for picture…');
  if (state.preview_fps === 0) ph.textContent = 'Preview off';
  if (!t.preview || state.preview_fps === 0) { $('img', box).hidden = true; ph.hidden = false; }
}

function renderProbe() {
  const show = (kind, text) => {
    $('#encLine').className = 'tbLine two ' + kind;
    const line = $('#encLine span');
    if (line.textContent !== text) line.textContent = line.title = text;
  };
  if (state.probing) { show('wait', 'checking (CBR, sessions)…'); return; }
  if (state.probe_error) { show('bad', 'failed: ' + state.probe_error); return; }
  const ok = (state.probe?.encoders || []).filter(e => e.usable).map(e => `${backendName[e.name] || e.name} ${codecName(e.codec)}`);
  if (ok.length) show('live', 'ready: ' + ok.join(' · ')); else show('bad', 'no encoder keeps CBR on this PC');
  const table = $('#probeTable');
  if (table.dataset.done) return;
  table.dataset.done = '1';
  table.innerHTML = '<tr><th>Encoder</th><th>Codec</th><th>Opens</th><th>CBR</th><th>Measured</th><th>ms/frame (720p)</th><th>Sessions</th><th>Use</th><th>Note</th></tr>';
  for (const e of state.probe.encoders) {
    const tr = el('tr');
    const yes = v => v ? '✓ yes' : '✗ no';
    const share = 100 * e.encode_ms / 20;
    const ms = e.encode_ms ? (share >= 60 ? '▲ ' : '') + `${num(e.encode_ms, 1)} (${num(share)} % of 20)` : '–';
    [e.name, codecName(e.codec), yes(e.open), yes(e.cbr), e.kbps ? `${e.kbps} kbit/s (target 4000)` : '–', ms, e.sessions ? (e.sessions >= 6 ? '6 or more' : e.sessions) : '–', e.usable ? '✓ usable' : '✗ locked', e.error || '']
      .forEach((v, k) => tr.appendChild(el('td', k === 8 ? 'note' : k === 5 ? level(share, 60, 85) : '', String(v))));
    table.appendChild(tr);
  }
}

// ---- receive tile ----
function outputText(r, m) {
  const o = m && m.output;
  if (!o) return outLabel(r.output) + (r.output.startsWith('hdmi:') ? ' (not yet available)' : '');
  if (o.problem) return `${o.target}: ${o.problem}`;
  if (o.kind === 'sdi') return `${o.target} · ${o.mode || 'waiting for the picture'}`;
  return `${o.kind === 'ndi' ? 'NDI' : 'OMT'} ${o.target}` + (o.mode ? ` · ${o.mode}` : '') + ` · ${o.connections} connection(s)`;
}
// SDI counters of the card and the playout; they count since the output started.
function outputDetail(m) {
  const o = m && m.output;
  if (!o) return '–';
  const convert = ` · convert ${num(m.convert_ms, 1)} ms`;
  if (o.kind === 'omt' || o.kind === 'ndi') return `${num(o.pictures)} pictures sent · ${num(o.errors)} errors` + convert;
  return `late ${num(o.late)} · dropped ${num(o.dropped)} · repeated ${num(o.repeated)} · black ${num(o.black)} · silent samples ${num(o.silent)} · resyncs ${num(o.resyncs)} · sound wait ${num(o.sound_wait_ms)} ms` + convert;
}
// received sound (0.2.8, as in the receiver): one bar per channel; framed: the channels going to the output
function drawRecvLevels() {
  const v = state.recv, m = v.media, s = v.srt, live = s && s.state === 'connected';
  const lv = live ? levelsOf(4, (m && m.levels) || []) : [];
  const box = $('#recvLevels');
  box.title = lv.length ? `Received sound: ${lv.length} channel${lv.length > 1 ? 's' : ''}, peak of each` : 'No sound received';
  if (lv.length) { setBars(box, lv, lv.length, recvSent(state.receiver.sound)); return; }
  const text = v.on && live ? 'no sound' : '';
  if (!box.classList.contains('none') || box.textContent !== text) { box.classList.add('none'); box.innerHTML = `<p>${text}</p>`; }
}
function renderReceiver() {
  const r = state.receiver, v = state.recv, m = v.media, s = v.srt, live = s && s.state === 'connected';
  $('#recvName').textContent = r.name || 'Receive';
  const target = r.host ? `${r.host}:${r.port}` : 'no host set';
  $('#recvSub').textContent = `SRT caller ← ${target}`;
  let cls, text;
  if (!v.on) [cls, text] = ['off', '■ Off'];
  else if (v.error && !s) [cls, text] = ['bad', '! Error'];
  else if (!live) [cls, text] = ['wait', '◌ Calling…'];
  else if (m && m.signal) [cls, text] = ['on', '● Receiving'];
  else [cls, text] = ['wait', '● Connected · no picture'];
  const b = $('#recvBadge'); b.className = 'badge ' + cls; b.textContent = text;
  $('#recvTile').classList.toggle('live', v.on && !!live);
  setKpis($('#recvKpis'), [
    ['Mbit/s on wire', live ? num(s.mbps, 2) : '–'],
    ['RTT ms', live ? num(s.rtt_ms, s.rtt_ms < 10 ? 1 : 0) : '–', live && s.rtt_ms * 4 > (s.latency_ms || r.latency) ? 'warn' : ''],
    ['Decoded fps', m && m.signal ? num(m.fps, 1) : '–'],
    ['Decode errors', m ? num(v.shown_errors) : '–', m && v.shown_errors ? 'warn' : ''],
  ]);
  const hist = push('recv', v.on ? (live ? s.mbps : 0) : null);
  drawSpark($('#recvSpark'), hist, peak(1, hist) * 1.3);
  drawRecvLevels();
  setFacts($('#recvFacts'), [
    ['Picture', m && m.signal ? `${codecName(m.codec)} ${format(m)} · ${m.width}x${m.height}` : '–'],
    ['Decoder', m ? decoderLabel[m.decoder] || m.decoder || '–' : r.decoder],
    ['Audio', (m && m.audio ? m.audio : '–') + (r.sound && r.sound !== 'all' ? ` → ${recvSoundLabel(r.sound).replace(/ · .*/, '')}` : '')],
    ['Frames', m ? num(m.frames) : '–'],
    ['Stream ID', r.streamid || '–'],
    ['Latency', latencyText(r.latency, s)],
    ['Connected', live ? duration(s.since) : '–'],
    ['Reconnects', s ? num(s.reconnects) : '–'],
    ['Received', s ? bytes(s.bytes) : '–'],
    ['Packets', s ? num(s.received) : '–'],
    ['Lost', s ? num(s.lost) : '–'],
    ['Retrans', s ? num(s.retrans) : '–'],
    ['SRT drops', s ? num(v.shown_drops) : '–'],
    ['Receive buffer', live ? `${num(s.buf_ms)} ms` : '–'],
    ['Output', outputText(r, m), true],
    ['Out detail', outputDetail(m), true],
  ]);
  $('#recvMsg').textContent = v.on ? (v.error || (m && m.output && m.output.problem) || (s && !live ? s.error : '') || '') : '';
  const btn = $('#recvBtn'); btn.textContent = v.on ? 'Stop' : 'Start'; btn.className = v.on ? 'stop' : 'primary';
  const ph = $('#recvPh'); ph.textContent = !v.on ? 'Off' : 'Waiting for picture…';
  if (state.preview_fps === 0) ph.textContent = 'Preview off';
  if (!v.preview || state.preview_fps === 0) { $('#recvImg').hidden = true; ph.hidden = false; }
}
$('#recvBtn').onclick = async ev => {
  const on = state.recv.on;
  ev.target.disabled = true;
  try { await api('POST', `/api/receiver/${on ? 'stop' : 'start'}`, {}); await refresh(); }
  catch (e) { $('#recvMsg').textContent = e.message; }
  finally { ev.target.disabled = false; }
};
function outLabel(o) { if (o === 'none') return 'preview only'; if (o === 'omt') return 'OMT'; if (o === 'ndi') return 'NDI'; if (o.startsWith('hdmi:')) return `HDMI (display ${o.slice(5)})`; return sourceLabel(o).replace('SDI', 'SDI out'); }

// Every refresh also adds one point to the history lines; two refreshes never run at once.
// refresh() always ends with a state read after the call: if a read is running already (the regular one), one more
// follows it, shared by everyone who asks meanwhile. (Before 0.1.18 it returned at once, and whoever waited on it
// after saving sometimes got the old state, e.g. the old test chart format in the open tile dialog.)
let refreshRun = null, refreshNext = null;
function refresh() {
  if (!refreshRun) {
    refreshRun = refreshOnce().finally(() => { refreshRun = null; });
    return refreshRun;
  }
  if (!refreshNext) refreshNext = refreshRun.then(() => { refreshNext = null; return refresh(); });
  return refreshNext;
}
async function refreshOnce() {
  try {
    state = await api('GET', '/api/state');
    $('#probeLine').textContent = '';
    const rateBox = $('#previewRate');
    if (document.activeElement !== rateBox) rateBox.value = String(state.preview_fps);
    for (const [box, value] of [[$('#defHost'), state.default_host], [$('#defPort'), state.default_port], [$('#defLatency'), state.default_latency]])
      if (document.activeElement !== box && !box.dataset.bad) box.value = value;
    $('#credit').textContent = `Version ${state.version}${state.srt_version ? ' | libsrt ' + state.srt_version : ''} | Peter Aellig`;
    for (let i = 0; i < 4; i++) renderTile(i);
    renderSystem();
    renderReceiver();
    renderProbe();
    renderProductions();
  } catch { $('#probeLine').textContent = 'Program not reachable'; $('#probeLine').className = 'probe err'; }
}

// Pictures: one waiting request for all tiles (0..3 send, 4 receive), about 12.5 pictures per second each.
const have = [0, 0, 0, 0, 0];
const pictureOf = i => i < 4 ? $('img', tiles[i]) : $('#recvImg');
async function pollPreviews() {
  let wait = 0;
  try {
    const list = await api('GET', `/api/previews?have=${have.join(',')}`);
    for (const p of list) {
      have[p.i] = p.seq;
      if (p.levels && state) { takeFast(p.i, p.levels); p.i < 4 ? drawSendLevels(p.i) : drawRecvLevels(); }
      const wanted = state && (p.i < 4 ? state.tiles[p.i].preview : state.recv.preview);
      if (wanted && state.preview_fps !== 0) pictureOf(p.i).src = 'data:image/jpeg;base64,' + p.jpg;
    }
  } catch { wait = 1000; }
  setTimeout(pollPreviews, wait);
}

// ---- settings dialog ----
// inputs of a send tile: the test chart, the OMT sources found, the SDI inputs
// OMT is always listed as a group: the sources found, a note while searching or when none is found, and an
// entry for an address typed by hand (omt://host:port), for a source the search does not see.
let omtSearching = false;
const omtManual = 'omt-address';
function fillSources(select, withTest) {
  select.innerHTML = '';
  if (withTest) select.appendChild(new Option(sourceLabel('chart'), 'chart'));
  const group = (label, items, none) => {
    const g = document.createElement('optgroup');
    g.label = label;
    for (const [text, value] of items) g.appendChild(new Option(text, value));
    if (!items.length && none) { const o = new Option(none, ''); o.disabled = true; g.appendChild(o); }
    select.appendChild(g);
    return g;
  };
  const omt = group('OMT', (state.omt || []).map(a => [`OMT · ${a}`, `omt:${a}`]), omtSearching ? 'searching the network …' : 'no OMT source found on the network');
  omt.appendChild(new Option('OMT · address typed in …', omtManual));
  group('NDI', (state.ndi || []).map(a => [`NDI · ${a}`, `ndi:${a}`]),
    omtSearching ? 'searching the network …' : state.ndi_error ? 'NDI runtime missing: ndi.video/tools' : 'no NDI source found on the network');
  group('SDI', (state.sdi || []).map(d => [`SDI ${d.port} · ${d.name}`, `sdi:${d.port}`]), 'no SDI input found');
}
function omtAddrShow() {
  const manual = $('#srcSelect').value === omtManual;
  $('#omtAddrRow').hidden = !manual;
  if (manual && !$('#omtAddr').value) $('#omtAddr').focus();
}
$('#srcSelect').addEventListener('change', omtAddrShow);
function openDialog(which) {
  editing = which;
  const f = $('#dlgForm');
  $('#dlgErr').textContent = '';
  const recv = which === 'recv';
  $('#sendFields').hidden = recv; $('#recvFields').hidden = !recv;
  let c, hasPass;
  if (recv) {
    c = state.receiver; hasPass = state.has_recv_passphrase;
    $('#dlgTitle').textContent = 'Receive';
    const out = $('#outSelect'); out.innerHTML = '';
    out.appendChild(new Option('No output (preview only)', 'none'));
    for (const d of state.sdi || []) {
      const used = state.tiles.some(t => t.config.on && t.config.source === `sdi:${d.port}`);
      const o = new Option(`SDI out ${d.port} · ${d.name}` + (used ? ' (in use as input)' : ''), `sdi:${d.port}`);
      o.disabled = used; out.appendChild(o);
    }
    out.appendChild(new Option('OMT', 'omt'));
    out.appendChild(new Option(state.ndi_error ? 'NDI (runtime missing)' : 'NDI', 'ndi'));
    if (![...out.options].some(o => o.value === c.output)) out.appendChild(new Option(c.output, c.output));
    f.rname.value = c.name; f.output.value = c.output; f.decoder.value = c.decoder || 'auto'; f.omt_name.value = c.omt_name || ''; f.rsound.value = c.sound || 'all';
  } else {
    c = state.tiles[which].config; hasPass = state.has_passphrase[which];
    $('#dlgTitle').textContent = `Send ${which + 1}`;
    omtSearching = true;
    fillSources($('#srcSelect'), true);
    if (![...f.source.options].some(o => o.value === c.source)) f.source.appendChild(new Option(sourceLabel(c.source) + ' (not found)', c.source));
    $('#omtAddr').value = c.source.startsWith('omt:') ? c.source.slice(4) : '';
    $('#omtAddrRow').hidden = true;
    searchOmt(which);
    f.tally_cam.replaceChildren(...[1, 2, 3, 4].map(n => new Option(`Camera ${n}`, n === which + 1 ? 0 : n)), new Option('none', -1)); // 0 = the number of the tile
    f.tally_cam.value = String(c.tally_cam === which + 1 ? 0 : c.tally_cam || 0);
    f.name.value = c.name; f.source.value = c.source; f.codec.value = c.codec; f.backend.value = c.backend; f.preset.value = c.preset || 'p4';
    f.resolution.value = String(c.resolution); f.kbps.value = c.kbps; f.cbr.checked = c.cbr !== false; f.keyframes.value = ['key1', 'key2', 'refresh'].includes(c.keyframes) ? c.keyframes : 'request'; f.sound.value = c.sound; f.akbps.value = String(c.akbps || 192);
  }
  const use = $('#useDefault');
  use.title = state.default_host ? `Host ${state.default_host}, port ${state.default_port}, latency ${state.default_latency} ms (from General setup)` : 'No default listener IP is set yet (General setup)';
  f.host.value = c.host; f.port.value = c.port; f.streamid.value = c.streamid; f.latency.value = c.latency;
  f.passphrase.value = ''; f.passphrase.placeholder = hasPass ? 'stored (leave empty to keep)' : 'empty = none';
  f.passphrase.dataset.had = hasPass ? '1' : '';
  f.keylen.value = String(c.keylen || 16);
  $('#dlg').showModal();
}
// OMT sources come and go: each time a send dialog opens, search again (up to 3 s) and refill the input list.
// The chosen input stays selected, also when it is not (or no longer) found.
async function searchOmt(which) {
  try { await Promise.all([api('POST', '/api/omt/refresh', {}), api('POST', '/api/ndi/refresh', {})]); await refresh(); } catch { /* the list says what is known */ }
  omtSearching = false;
  if (editing !== which || !$('#dlg').open) return;
  const select = $('#srcSelect'), keep = select.value;
  fillSources(select, true);
  if (![...select.options].some(o => o.value === keep)) select.appendChild(new Option(sourceLabel(keep) + ' (not found)', keep));
  select.value = keep;
}
// Takes the default SRT target into the fields; Save keeps it.
$('#useDefault').onclick = () => {
  const f = $('#dlgForm');
  f.port.value = state.default_port;
  f.latency.value = state.default_latency;
  if (state.default_host) f.host.value = state.default_host;
  $('#dlgErr').textContent = state.default_host ? '' : 'No default listener IP is set in General setup; only port and latency were taken over.';
  $('#dlgSave').focus(); // so that Enter saves, as everywhere in this window
};
$('#recvEdit').onclick = () => openDialog('recv');
$('#dlgCancel').onclick = () => $('#dlg').close();
$('#dlgSave').onclick = async ev => {
  ev.preventDefault();
  const f = $('#dlgForm');
  const keep = f.passphrase.value === '' && f.passphrase.dataset.had === '1';
  const srt = { host: f.host.value.trim(), port: Number(f.port.value), streamid: f.streamid.value.trim(), passphrase: f.passphrase.value, latency: Number(f.latency.value), keep_passphrase: keep };
  try {
    if (editing === 'recv') {
      await api('PUT', '/api/receiver', { ...srt, name: f.rname.value, output: f.output.value, decoder: f.decoder.value, omt_name: f.omt_name.value, sound: f.rsound.value, keylen: Number(f.keylen.value) });
    } else {
      let source = f.source.value;
      if (source === omtManual) {
        const addr = $('#omtAddr').value.trim();
        if (!addr) { $('#dlgErr').textContent = 'Type the OMT address, e.g. omt://192.168.1.20:6400'; $('#omtAddr').focus(); return; }
        source = 'omt:' + addr;
      }
      await api('PUT', `/api/tiles/${editing + 1}`, { ...srt, name: f.name.value, source, codec: f.codec.value, backend: f.backend.value, preset: f.preset.value,
        tally_cam: Number(f.tally_cam.value), resolution: Number(f.resolution.value), kbps: Number(f.kbps.value), cbr: f.cbr.checked, keyframes: f.keyframes.value, sound: f.sound.value, akbps: Number(f.akbps.value), keylen: Number(f.keylen.value) });
    }
    $('#dlg').close();
    refresh();
  } catch (e) { $('#dlgErr').textContent = e.message; }
};

// Short messages beside the title of a box: they never take a line of their own, so nothing moves.
const sayTimer = new Map();
function say(box, text, bad) {
  box.textContent = box.title = text;
  box.className = 'gNote' + (bad ? ' err' : '');
  clearTimeout(sayTimer.get(box));
  sayTimer.set(box, setTimeout(() => { sayTimer.delete(box); box.textContent = box.title = ''; if (state) renderProductions(); }, bad ? 6000 : 2500));
}
// The first click asks, the second within 4 seconds does it.
function sure(button, action) {
  if (button.dataset.word) { clearTimeout(button.sure); button.unsure(); action(); return; }
  button.dataset.word = button.textContent;
  button.style.minWidth = button.offsetWidth + 'px';
  button.textContent = 'Sure?';
  button.classList.add('stop');
  button.unsure = () => { button.textContent = button.dataset.word; delete button.dataset.word; button.classList.remove('stop'); };
  button.sure = setTimeout(button.unsure, 4000);
}
// A floating window: the program can be used while it is open. It opens beside its button and is moved by its title.
let frontmost = 20;
function toFront(dlg) { dlg.style.zIndex = ++frontmost; }
document.addEventListener('pointerdown', ev => {
  const dlg = ev.target.closest('dialog.float, #talkDlg');
  if (dlg) toFront(dlg);
}, true);
function floatWindow(dlg, opener, fill) {
  const head = $('.floatHead', dlg);
  const place = (x, y) => { // always wholly reachable
    dlg.style.left = Math.max(0, Math.min(x, innerWidth - dlg.offsetWidth)) + 'px';
    dlg.style.top = Math.max(0, Math.min(y, innerHeight - dlg.offsetHeight)) + 'px';
  };
  opener.addEventListener('click', () => {
    if (dlg.open) { dlg.close(); return; }
    fill();
    const r = opener.getBoundingClientRect();
    dlg.show();
    toFront(dlg);
    // the first time below the button, or above it when there is no room; then where it was
    if (!dlg.style.left) place(r.right - dlg.offsetWidth, r.bottom + 10 + dlg.offsetHeight <= innerHeight ? r.bottom + 10 : r.top - 10 - dlg.offsetHeight);
    else place(dlg.offsetLeft, dlg.offsetTop);
  });
  $('.floatClose', dlg).addEventListener('click', () => dlg.close());
  dlg.addEventListener('keydown', ev => { if (ev.key === 'Escape') dlg.close(); });
  addEventListener('resize', () => { if (dlg.open) place(dlg.offsetLeft, dlg.offsetTop); });
  head.addEventListener('pointerdown', ev => {
    if (ev.button || ev.target.closest('button')) return;
    const dx = ev.clientX - dlg.offsetLeft, dy = ev.clientY - dlg.offsetTop;
    const move = e => place(e.clientX - dx, e.clientY - dy);
    head.setPointerCapture(ev.pointerId);
    head.addEventListener('pointermove', move);
    head.addEventListener('lostpointercapture', () => head.removeEventListener('pointermove', move), { once: true });
    ev.preventDefault();
  });
}

for (const box of [$('#defHost'), $('#defPort'), $('#defLatency')]) {
  box.onchange = async () => {
    try {
      await api('PUT', '/api/defaults', { host: $('#defHost').value.trim(), port: Number($('#defPort').value), latency: Number($('#defLatency').value) });
      say($('#defMsg'), '✓ saved');
      for (const other of [$('#defHost'), $('#defPort'), $('#defLatency')]) other.dataset.bad = '';
    } catch (e) { say($('#defMsg'), e.message, true); box.dataset.bad = '1'; }
    refresh();
  };
  box.onkeydown = ev => { if (ev.key === 'Enter') box.blur(); };
}
// Window: opened again by hand or daily (reopen_windows.go).
async function loadWindow() {
  const w = await api('GET', '/api/window');
  $('#winDaily').checked = w.daily; $('#winTime').value = w.time; $('#winNow').disabled = !w.open;
}
async function saveWindow() {
  try { await api('PUT', '/api/window', { daily: $('#winDaily').checked, time: $('#winTime').value }); say($('#winMsg'), 'saved'); }
  catch (e) { say($('#winMsg'), e.message, true); loadWindow().catch(() => {}); }
}
$('#winDaily').onchange = saveWindow;
$('#winTime').onchange = () => { if ($('#winTime').value) saveWindow(); };
$('#winNow').onclick = async () => {
  try { await api('POST', '/api/window/reopen', {}); } catch (e) { say($('#winMsg'), e.message, true); }
};
loadWindow().catch(() => {});

$('#previewRate').onchange = async ev => {
  try { await api('PUT', '/api/preview-rate', { fps: Number(ev.target.value) }); }
  catch (e) { say($('#rateMsg'), e.message, true); }
  ev.target.blur();
  refresh();
};
// ---- productions ----
// The list holds everything in the folder «productions» of this program. ● = the loaded one: "Save" stores into it.
// "Import" and "Save as" open the file windows of Windows (filedialog_windows.go).
let prodShown = '';
function renderProductions() {
  const p = state.production, list = $('#prodList');
  const key = JSON.stringify([p.list, p.current]);
  if (list.dataset.key !== key) { // rebuilt only when something changes, so a selection stays
    const chosen = p.current !== prodShown ? p.current : list.value;
    list.innerHTML = '';
    for (const n of p.list) list.appendChild(new Option((n === p.current ? '● ' : '○ ') + n, n));
    list.value = p.list.includes(chosen) ? chosen : p.current;
    list.dataset.key = key;
    prodShown = p.current;
  }
  const m = $('#prodMsg');
  if (!sayTimer.has(m)) {
    m.textContent = p.current ? `${p.current} · ${p.changed ? 'changed' : 'saved'}` : 'no production loaded';
    m.title = m.textContent;
    m.className = 'gNote' + (p.current && p.changed ? ' wait' : ' calm');
  }
  $('#prodLoad').disabled = $('#prodDelete').disabled = !list.value;
}
const activeStreams = () => state.tiles.filter(t => t.config.on).length + (state.recv.on ? 1 : 0);
async function prodDo(action, done) {
  try { const r = await action(); const text = typeof done === 'function' ? done(r) : done; if (text) say($('#prodMsg'), text); }
  catch (e) { say($('#prodMsg'), e.message, true); }
  await refresh();
}
$('#prodSave').onclick = () => {
  const name = state.production.current;
  if (!name) { say($('#prodMsg'), 'no production loaded: use New first', true); return; }
  prodDo(() => api('PUT', `/api/productions/${encodeURIComponent(name)}`, {}), '✓ saved');
};
// New: only a name, the production goes into the list. "Save as" is for files in other places.
floatWindow($('#encDlg'), $('#encShow'), () => {});
floatWindow($('#newDlg'), $('#prodNew'), () => { $('#newName').value = ''; setTimeout(() => $('#newName').focus()); });
$('#newForm').onsubmit = async ev => {
  ev.preventDefault();
  const name = $('#newName').value.trim();
  if (!name) { say($('#newNote'), 'enter a name', true); return; }
  if (state.production.list.some(n => n.toLowerCase() === name.toLowerCase())) { say($('#newNote'), 'this name exists already', true); return; }
  try { await api('PUT', `/api/productions/${encodeURIComponent(name)}`, {}); }
  catch (e) { say($('#newNote'), e.message, true); return; }
  $('#newDlg').close();
  say($('#prodMsg'), '✓ created');
  refresh();
};
$('#prodSaveAs').onclick = () => prodDo(() => api('POST', '/api/save-production-as', {}), r => !r.path ? '' : r.listed ? '✓ saved' : `✓ written to ${r.path}`);
$('#prodImport').onclick = () => prodDo(() => api('POST', '/api/import-production', {}), r => !r.path ? '' : r.name ? `✓ "${r.name}" imported, not loaded yet` : 'not imported');
$('#prodLoad').onclick = () => {
  const name = $('#prodList').value;
  if (!name) return;
  const warn = [];
  if (activeStreams()) warn.push(`${activeStreams()} stream(s) are active and will be STOPPED.`);
  if (state.production.changed) warn.push(`The changes since "${state.production.current}" was saved are lost.`);
  if (!state.production.current) warn.push('The current setup is not stored as a production and will be replaced.');
  if (warn.length && !confirm(`Load "${name}"?\n\n${warn.join('\n')}`)) return;
  prodDo(() => api('POST', `/api/productions/${encodeURIComponent(name)}/load`, {}), '✓ loaded, all streams are stopped');
};
$('#prodList').ondblclick = () => $('#prodLoad').click();
$('#prodList').onchange = () => { $('#prodLoad').disabled = $('#prodDelete').disabled = !$('#prodList').value; };
$('#prodDelete').onclick = () => {
  const name = $('#prodList').value;
  if (name) sure($('#prodDelete'), () => {
    if ($('#prodList').value !== name && $('#prodList').value) return; // another one was marked in between
    prodDo(() => api('DELETE', `/api/productions/${encodeURIComponent(name)}`, {}), '✓ deleted');
  });
};

// ---- help window (text in help.html, loaded when first opened) ----
let helpLoaded = false;
$('#helpOpen').onclick = async () => {
  const dlg = $('#helpDlg'), body = $('#helpBody');
  dlg.showModal();
  if (helpLoaded) return;
  try {
    const r = await fetch('help.html');
    if (!r.ok) throw new Error(r.statusText);
    body.innerHTML = await r.text();
    for (const b of body.querySelectorAll('[data-help]')) b.onclick = () => $('#' + b.dataset.help).scrollIntoView();
    body.scrollTop = 0;
    helpLoaded = true;
  } catch (e) { body.textContent = 'The help text could not be loaded: ' + e.message; }
};
$('#helpClose').onclick = () => $('#helpDlg').close();

// ---- test chart window: one format for all tiles, the text of each send tile ----
// Nothing counts until the button Save: it sends format, switch and all texts at once, so a running tile restarts only
// once. Until then the window says «Not saved». Saved text sets fill the fields only.
const chartFormats = ['1080i50', '1080p50', '1080i59.94', '1080p59.94', '1080i60', '1080p60'];
const chartFields = [['title', 'Big line (e.g. the name of the line)'], ['subtitle', 'Second line'], ['feed', 'Top right, line 1'], ['program', 'Top right, line 2'], ['speech', 'Announcement (spoken in English)']];
let chartTimer = null, chartDirty = false, chartBusy = false;
// the message beside the title: a short note for 2 s, otherwise whether something is not saved yet
function chartShowDirty() {
  const m = $('#chartMsg');
  m.textContent = chartDirty ? 'Not saved' : ''; m.className = 'chartMsg' + (chartDirty ? ' warn' : '');
}
function chartSay(text, bad, stay) {
  const m = $('#chartMsg');
  m.textContent = text; m.className = 'chartMsg' + (bad ? ' err' : '');
  clearTimeout(chartTimer);
  if (!stay) chartTimer = setTimeout(chartShowDirty, bad ? 4000 : 2000);
}
function chartMark(dirty) { chartDirty = dirty; $('#chartSave').disabled = !dirty || chartBusy; chartShowDirty(); }
function chartFillSets(keep) {
  const sel = $('#chartSetList'), sets = state.chart_sets || [];
  sel.innerHTML = '';
  if (!sets.length) { const o = new Option('none saved yet', ''); o.disabled = true; sel.appendChild(o); }
  for (const s of sets) sel.appendChild(new Option(s.name, s.name));
  if (keep && sets.some(s => s.name === keep)) sel.value = keep;
  $('#chartSetLoad').disabled = $('#chartSetDelete').disabled = !sets.length;
}
function chartFieldsNow() {
  return state.tiles.map((t, i) => Object.fromEntries(chartFields.map(([f]) => [f, $(`#chart${i}_${f}`).value])));
}
function chartBuild(mark) {
  const sel = $('#chartFormat');
  sel.innerHTML = '';
  for (const f of chartFormats) sel.appendChild(new Option(f, f));
  sel.value = state.chart_format || '1080i50';
  $('#chartSpeech').checked = !!state.chart_speech;
  const list = $('#chartList');
  list.innerHTML = '';
  state.tiles.forEach((t, i) => {
    const c = t.config.chart || {};
    const row = el('div', 'chartRow' + (i === mark ? ' mark' : ''));
    const name = t.config.name && t.config.name !== `Send ${i + 1}` ? ' · ' + t.config.name : '';
    const used = t.config.source === 'chart' ? ' · input is the test chart' : '';
    const copy = i === 0 ? '<button type="button" class="ghost chartCopy" id="chartCopy" title="Put all fields of Send 1 into Send 2, 3 and 4 (then change what differs, and Save)">Copy to Send 2–4</button>' : '';
    row.innerHTML = `<h3>Send ${i + 1} <span class="dim small">${esc(name + used)}</span>${copy}</h3><div class="formGrid">`
      + chartFields.map(([f, label]) => `<label class="${f === 'title' || f === 'speech' ? 'wide' : ''}">${label}<input id="chart${i}_${f}" maxlength="${f === 'speech' ? 300 : 80}"${f === 'speech' ? ' placeholder="empty: title and subtitle"' : ''}></label>`).join('') + '</div>';
    list.appendChild(row);
    for (const [f] of chartFields) $(`#chart${i}_${f}`).value = c[f] || '';
    row.addEventListener('keydown', ev => { if (ev.key === 'Enter') ev.target.blur(); });
  });
  $('#chartCopy').onclick = () => {
    for (let i = 1; i < state.tiles.length; i++) for (const [f] of chartFields) $(`#chart${i}_${f}`).value = $(`#chart0_${f}`).value;
    chartLeadNow(); chartMark(true); chartSay('Send 1 copied to Send 2–4.');
  };
  chartFillSets();
  chartLeadNow();
  chartMark(false);
}
// Send 1 leads: typing in a field of Send 1 changes the same field of Send 2-4 as long as it still has the same text
// as Send 1 had (a field changed on its own keeps its text).
let chartLead = {};
function chartLeadNow() { chartLead = Object.fromEntries(chartFields.map(([f]) => [f, $(`#chart0_${f}`).value])); }
$('#chartList').addEventListener('input', ev => {
  const m = /^chart0_(\w+)$/.exec(ev.target.id || '');
  if (m && m[1] in chartLead) {
    for (let i = 1; i < state.tiles.length; i++) {
      const box = $(`#chart${i}_${m[1]}`);
      if (box.value === chartLead[m[1]]) box.value = ev.target.value;
    }
    chartLead[m[1]] = ev.target.value;
  }
});
// any change of a field, the format or the switch: not saved yet
$('#chartList').addEventListener('input', () => chartMark(true));
$('#chartFormat').onchange = () => chartMark(true);
$('#chartSpeech').onchange = () => chartMark(true);
// the Input list of an open tile dialog names the format: keep it in line
function chartRelabel() { for (const o of $('#srcSelect').options) if (o.value === 'chart') o.text = sourceLabel('chart'); }
$('#chartSave').onclick = async () => {
  const body = { format: $('#chartFormat').value, speech: $('#chartSpeech').checked, tiles: chartFieldsNow() };
  chartBusy = true; $('#chartSave').disabled = true;
  if (body.speech) chartSay('Saving, making new announcements …', false, true);
  try {
    await api('PUT', '/api/chart', body);
    await refresh();
    chartBusy = false; chartMark(false); chartRelabel();
    if (state.speech_error) chartSay(state.speech_error, true); else chartSay('Saved.');
  } catch (e) { chartBusy = false; chartMark(true); chartSay(e.message, true); }
};
$('#chartSetLoad').onclick = () => {
  const s = (state.chart_sets || []).find(x => x.name === $('#chartSetList').value);
  if (!s) return;
  s.tiles.forEach((c, i) => { for (const [f] of chartFields) $(`#chart${i}_${f}`).value = c[f] || ''; });
  chartLeadNow();
  $('#chartSetName').value = s.name;
  chartMark(true);
  chartSay(`«${s.name}» loaded, Save to use it.`);
};
$('#chartSetSave').onclick = async () => {
  const name = $('#chartSetName').value.trim();
  if (!name) { chartSay('Name for the text set?', true); $('#chartSetName').focus(); return; }
  if ((state.chart_sets || []).some(s => s.name.toLowerCase() === name.toLowerCase()) && !confirm(`Replace the saved texts «${name}»?`)) return;
  try { await api('PUT', '/api/chart/sets', { name, tiles: chartFieldsNow() }); await refresh(); chartFillSets(name); chartSay(`Texts kept as «${name}».`); }
  catch (e) { chartSay(e.message, true); }
};
$('#chartSetDelete').onclick = async () => {
  const name = $('#chartSetList').value;
  if (!name || !confirm(`Delete the saved texts «${name}»?`)) return;
  try { await api('DELETE', `/api/chart/sets?name=${encodeURIComponent(name)}`); await refresh(); chartFillSets(); chartSay(`«${name}» deleted.`); }
  catch (e) { chartSay(e.message, true); }
};
function chartOpenWindow(mark) {
  const dlg = $('#chartDlg');
  dlg.style.margin = dlg.style.left = dlg.style.top = dlg.style.right = dlg.style.bottom = '';
  chartBuild(mark);
  dlg.showModal();
  if (mark != null) { const box = $(`#chart${mark}_title`); box.scrollIntoView({ block: 'nearest' }); box.focus(); }
}
$('#chartOpen').onclick = () => chartOpenWindow(null);
$('#chartPick').onclick = () => chartOpenWindow(typeof editing === 'number' ? editing : null);
// closing with changes not saved asks first (also Esc)
function chartMayClose() { return !chartDirty || confirm('The changes are not saved. Close without saving?'); }
$('#chartClose').onclick = () => { if (chartMayClose()) $('#chartDlg').close(); };
$('#chartDlg').addEventListener('cancel', ev => { if (!chartMayClose()) ev.preventDefault(); });
// the window moves with its title bar
{
  const dlg = $('#chartDlg'), bar = $('.chartDrag');
  bar.addEventListener('pointerdown', ev => {
    if (ev.target.closest('button')) return;
    const r = dlg.getBoundingClientRect(), dx = ev.clientX - r.left, dy = ev.clientY - r.top;
    // with fixed left/top and no right/bottom the window keeps its size while it moves
    dlg.style.margin = '0'; dlg.style.right = 'auto'; dlg.style.bottom = 'auto'; dlg.style.left = r.left + 'px'; dlg.style.top = r.top + 'px';
    bar.setPointerCapture(ev.pointerId);
    const move = e => {
      dlg.style.left = Math.max(0, Math.min(innerWidth - 80, e.clientX - dx)) + 'px';
      dlg.style.top = Math.max(0, Math.min(innerHeight - 40, e.clientY - dy)) + 'px';
    };
    const up = () => { bar.removeEventListener('pointermove', move); bar.removeEventListener('pointerup', up); };
    bar.addEventListener('pointermove', move);
    bar.addEventListener('pointerup', up);
  });
}

// Date and time under the version, as in the other programs.
function tickClock() {
  const now = new Date();
  $('#clock').textContent = now.toLocaleDateString('de-CH', { day: '2-digit', month: '2-digit', year: 'numeric' }) + '  ' + now.toLocaleTimeString('de-CH');
}
tickClock();
setInterval(tickClock, 500);
buildTiles();
refresh().then(() => {
  const n = Number(new URLSearchParams(location.search).get('settings'));
  if (state && n >= 1 && n <= 4) openDialog(n - 1);
});
setInterval(refresh, 1000);
{
  const img = $('#recvImg');
  img.onload = () => { img.hidden = false; $('#recvPh').hidden = true; };
  img.onerror = () => { img.hidden = true; $('#recvPh').hidden = false; };
}
pollPreviews();

// Short text of the key picture setting for the Codec fact.
// "On request" needs a receiver that asks (fastvideo receiver, also through SRT Bridge). vMix and OBS never do: after lost
// data their picture stays broken. A fastvideo receiver asks as soon as it is connected, so 10 s are plenty.
function keyWarning(c, s, live) {
  if (!live || s.key_asked || ['key1', 'key2', 'refresh'].includes(c.keyframes) || Date.now() / 1000 - s.since < 10) return '';
  return '▲ No receiver asks for key pictures: for vMix or OBS choose "Key picture every 2 s"';
}
function keyframesText(k) {
  return ({ key1: 'key 1 s', key2: 'key 2 s', refresh: 'intra refresh' })[k] || 'key on request';
}
