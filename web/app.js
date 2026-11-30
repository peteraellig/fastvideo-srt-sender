'use strict';
// FastVideo Streamer interface: polls /api/state once a second, pictures from /api/previews.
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
  if (src === 'test') return 'Test pattern';
  if (src === 'testi') return 'Test 1080i50';
  if (src === 'black') return 'Test: black + silence';
  const port = Number(src.split(':')[1]);
  const dev = (state?.sdi || []).find(d => d.port === port);
  return `SDI ${port}` + (dev ? ` · ${dev.name}` : '');
}

// ---- sound choices ----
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
function polyline(values, max, cls) {
  const pts = values.map((v, i) => v == null ? null : `${(i * 120 / 59).toFixed(1)},${(23 - Math.min(1, v / max) * 22).toFixed(1)}`).filter(Boolean);
  return `<polyline class="${cls || ''}" points="${pts.join(' ')}"/>`;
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
  $('#pCpu').innerHTML = head('CPU', `${s.cpu_name} · ${s.threads} threads`)
    + `<div class="big">${num(s.cpu)} %<small>Streamer ${num(s.app_cpu, 1)} %</small></div>` + bar(s.cpu)
    + sparkSvg([push('cpu', s.cpu), push('appcpu', s.app_cpu)], 100) + '<div class="line">solid: whole PC · dashed: Streamer · 60 s</div>';

  // With several cards the one that does video work right now is shown, otherwise the first.
  const video = x => Math.max(x.enc, x.dec, 0);
  const g = (s.gpus || []).reduce((best, x) => !best || video(x) > video(best) + 5 ? x : best, null);
  if (!g) {
    $('#pGpu').innerHTML = head('GPU', '') + '<div class="big">–</div><div class="line">no graphics card values</div>';
  } else {
    const vram = g.mem_total_mb > 0 ? 100 * g.mem_used_mb / g.mem_total_mb : -1;
    const win = g.source === 'windows';
    const foot = win ? (g.vendor === 0x8086 ? 'Windows counters · Intel counts Quick Sync mostly under video decode' : 'Windows counters')
      : `${g.temp >= 0 ? `${num(g.temp)} °C` : ''}${g.power_w >= 0 ? ` · ${num(g.power_w)} W` : ''}`;
    $('#pGpu').innerHTML = head('GPU', g.name + (s.gpus.length > 1 ? ` (+${s.gpus.length - 1})` : ''))
      + meter('3D', g.util) + meter(win ? 'V. enc' : 'Encoder', g.enc) + meter(win ? 'V. dec' : 'Decoder', g.dec) + (win ? meter('Copy', g.copy) : '') + meter('VRAM', vram)
      + sparkSvg([push('genc', Math.max(0, g.enc)), push('gdec', Math.max(0, g.dec))], 100)
      + `<div class="line" title="${esc(foot)}">${esc(foot)}</div>`;
  }

  const mem = s.mem_total ? 100 * s.mem_used / s.mem_total : 0;
  $('#pMem').innerHTML = head('RAM', `${gib(s.mem_total)} GB`)
    + `<div class="big">${gib(s.mem_used)} GB<small>${num(mem)} %</small></div>` + bar(mem)
    + sparkSvg([push('mem', mem)], 100) + `<div class="line">Streamer ${num(s.app_mem / 2 ** 20)} MB (incl. media and window)</div>`;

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
  $('#pNet').innerHTML = head('Network', `SRT out ${num(srtOut, 1)} Mbit/s (${sending.length}) · SRT in ${num(srtIn, 1)} Mbit/s`)
    + `<table class="nets"><tr><th>Adapter</th><th>Link</th><th>↑ Mbit/s</th><th>↓ Mbit/s</th><th>Load</th><th>Err / disc</th></tr>${rows || '<tr><td colspan="6">no physical adapter is up</td></tr>'}</table>`
    + sparkSvg([out, inn], max) + `<div class="line">solid: up · dashed: down · 60 s · top ${num(max, 1)} Mbit/s · errors since program start</div>`;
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
    t.innerHTML = `<div class="tileHead"><div class="title"><h2></h2><span class="sub"></span></div><span class="badge off"></span><button class="icon" title="Settings">⚙</button></div>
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
    ['RTT ms', live ? num(s.rtt_ms, s.rtt_ms < 10 ? 1 : 0) : '–', live && s.rtt_ms * 4 > c.latency ? 'warn' : ''],
    [budget ? `ms of ${num(budget)}` : 'ms/picture', m && m.encode_ms ? num(m.encode_ms, 1) : '–', level(share, 60, 85)],
    // Encoder: pictures this PC did not manage in time. Net: data given up by SRT or by the full send queue.
    [m && !m.settled && m.start_drops ? 'Start drops' : 'Encoder drops', m ? num(m.dropped) : '–', m && m.dropped ? 'warn' : ''],
    ['Net drops', s ? num(s.drops + s.overflow) : '–', s && s.drops + s.overflow ? 'high' : '', 'reset'],
  ]);
  const hist = push('tile' + i, c.on ? (live ? s.mbps : 0) : null);
  const nominal = (c.kbps * 1.12 + soundTracks(c.sound) * c.akbps * 1.2) / 1000; // transport rate the muxer fills up to
  $('.spark', box).innerHTML = polyline(hist, peak(nominal * 1.3, hist));

  // one bar per input channel (-60..0 dBFS); the channels this tile sends are framed
  const lv = (inp && inp.levels) || [];
  const sent = new Set();
  let m2;
  if (c.sound === 'all8' || c.sound === 'all16') for (let k = 1; k <= (c.sound === 'all16' ? 16 : 8); k++) sent.add(k);
  else if ((m2 = /^pair(\d)$/.exec(c.sound))) { sent.add(2 * m2[1] - 1); sent.add(2 * m2[1]); }
  else if ((m2 = /^mono(\d)$/.exec(c.sound))) sent.add(Number(m2[1]));
  $('.levels', box).innerHTML = Array.from({ length: Math.max(8, lv.length) }, (_, k) => {
    const db = lv[k] ?? -100;
    const height = Math.max(0, Math.min(100, (db + 60) / 60 * 100));
    return `<div class="${sent.has(k + 1) ? 'sent' : ''}" title="channel ${k + 1}: ${db <= -100 ? 'silent' : db + ' dBFS'}"><i class="${db >= -3 ? 'high' : ''}" style="height:${height}%"></i><span>${k + 1}</span></div>`;
  }).join('');
  const res = c.resolution ? `${c.resolution}p` : 'as input';
  setFacts($('.facts', box), [
    ['Input', inp ? (inp.signal ? `${format(inp)} · ${num(inp.fps, 1)} fps` : 'no signal') : '–'],
    ['Output', m && m.out ? m.out : res],
    ['Codec', `${codecName(c.codec)} · ${c.cbr ? 'CBR' : 'VBR'}`],
    ['Encoder', t.encoder ? backendName[t.encoder] || t.encoder : c.backend],
    ['Video', `${num(c.kbps)} kbit/s`],
    ['TS rate', c.cbr ? `${num(nominal, 2)} Mbit/s fixed` : 'variable'],
    ['Audio', c.sound === 'none' ? 'none' : `${soundLabel(c.sound).replace(/ \(.*/, '')} · ${soundTracks(c.sound)}×${c.akbps}k`],
    ['Frames', m ? num(m.frames) : '–'],
    ['Pipeline', m && m.path ? `${m.path.toUpperCase()} · prep ${num(m.prepare_ms, 1)} ms` : '–'],
    ['NVENC preset', !t.encoder || t.encoder.endsWith('_nvenc') ? c.preset || 'p4' : '–'],
    ['Stream ID', c.streamid || '–'],
    ['Latency', `${num(c.latency)} ms` + (state.has_passphrase[i] ? ` · 🔒 AES-${(c.keylen || 16) * 8}` : '')],
    ['Connected', live ? duration(s.since) : '–'],
    ['Reconnects', s ? num(s.reconnects) : '–'],
    ['Sent', s ? bytes(s.bytes) : '–'],
    ['Packets', s ? num(s.sent) : '–'],
    ['Retrans', s ? `${num(s.retrans)} (${num(retransPct, 2)} %)` : '–'],
    ['Reported lost', s ? num(s.lost) : '–'],
    ['SRT drops', s ? num(s.drops) : '–'],
    ['Send buffer', live ? `${num(s.buf_ms)} ms` : '–'],
    ['Pacer', live && c.cbr ? `${num(s.pace_ms)} ms` : '–'],
    ['Overflow', s ? num(s.overflow) : '–'],
  ]);
  $('.msg', box).textContent = c.on ? (t.error || (s && !live ? s.error : '') || '') : '';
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
  const line = $('#probeLine');
  if (state.probing) { line.textContent = 'Checking encoders (CBR, sessions)…'; return; }
  if (state.probe_error) { line.textContent = 'Encoder check failed: ' + state.probe_error; line.className = 'probe err'; return; }
  const ok = (state.probe?.encoders || []).filter(e => e.usable).map(e => `${backendName[e.name] || e.name} ${codecName(e.codec)}`);
  line.textContent = ok.length ? 'CBR ready: ' + ok.join(' · ') : 'No encoder keeps CBR on this PC';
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
  return `OMT ${o.target}` + (o.mode ? ` · ${o.mode}` : '') + ` · ${o.connections} connection(s)`;
}
// SDI counters of the card and the playout; they count since the output started.
function outputDetail(m) {
  const o = m && m.output;
  if (!o) return '–';
  const convert = ` · convert ${num(m.convert_ms, 1)} ms`;
  if (o.kind === 'omt') return `${num(o.pictures)} pictures sent · ${num(o.errors)} errors` + convert;
  return `late ${num(o.late)} · dropped ${num(o.dropped)} · repeated ${num(o.repeated)} · black ${num(o.black)} · silent samples ${num(o.silent)} · resyncs ${num(o.resyncs)} · sound wait ${num(o.sound_wait_ms)} ms` + convert;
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
    ['RTT ms', live ? num(s.rtt_ms, s.rtt_ms < 10 ? 1 : 0) : '–', live && s.rtt_ms * 4 > r.latency ? 'warn' : ''],
    ['Decoded fps', m && m.signal ? num(m.fps, 1) : '–'],
    ['Decode errors', m ? num(m.errors) : '–', m && m.errors ? 'warn' : ''],
  ]);
  const hist = push('recv', v.on ? (live ? s.mbps : 0) : null);
  $('#recvSpark').innerHTML = polyline(hist, peak(1, hist) * 1.3);
  setFacts($('#recvFacts'), [
    ['Picture', m && m.signal ? `${codecName(m.codec)} ${format(m)} · ${m.width}x${m.height}` : '–'],
    ['Decoder', m ? decoderLabel[m.decoder] || m.decoder || '–' : r.decoder],
    ['Audio', m && m.audio ? m.audio : '–'],
    ['Frames', m ? num(m.frames) : '–'],
    ['Stream ID', r.streamid || '–'],
    ['Latency', `${num(r.latency)} ms`],
    ['Connected', live ? duration(s.since) : '–'],
    ['Reconnects', s ? num(s.reconnects) : '–'],
    ['Received', s ? bytes(s.bytes) : '–'],
    ['Packets', s ? num(s.received) : '–'],
    ['Lost', s ? num(s.lost) : '–'],
    ['Retrans', s ? num(s.retrans) : '–'],
    ['SRT drops', s ? num(s.drops) : '–'],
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
function outLabel(o) { if (o === 'none') return 'preview only'; if (o === 'omt') return 'OMT'; if (o.startsWith('hdmi:')) return `HDMI (display ${o.slice(5)})`; return sourceLabel(o).replace('SDI', 'SDI out'); }

// Every refresh also adds one point to the history lines; two refreshes never run at once.
let busy = false;
async function refresh() {
  if (busy) return;
  busy = true;
  try {
    state = await api('GET', '/api/state');
    const rateBox = $('#previewRate');
    if (document.activeElement !== rateBox) rateBox.value = String(state.preview_fps);
    for (const [box, value] of [[$('#defHost'), state.default_host], [$('#defPort'), state.default_port], [$('#defLatency'), state.default_latency]])
      if (document.activeElement !== box && !box.dataset.bad) box.value = value;
    $('#credit').textContent = `Version ${state.version} | Peter Aellig`;
    for (let i = 0; i < 4; i++) renderTile(i);
    renderSystem();
    renderReceiver();
    renderProbe();
    renderProductions();
  } catch { $('#probeLine').textContent = 'Program not reachable'; }
  finally { busy = false; }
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
      const wanted = state && (p.i < 4 ? state.tiles[p.i].preview : state.recv.preview);
      if (wanted && state.preview_fps !== 0) pictureOf(p.i).src = 'data:image/jpeg;base64,' + p.jpg;
    }
  } catch { wait = 1000; }
  setTimeout(pollPreviews, wait);
}

// ---- settings dialog ----
function fillSources(select, withTest) {
  select.innerHTML = '';
  for (const d of state.sdi || []) select.appendChild(new Option(`SDI ${d.port} · ${d.name}`, `sdi:${d.port}`));
  if (withTest) {
    select.appendChild(new Option('Test pattern 720p50', 'test'));
    select.appendChild(new Option('Test: 1080i50, field motion', 'testi'));
    select.appendChild(new Option('Test: black 1080p50, silence', 'black'));
  }
}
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
    if (![...out.options].some(o => o.value === c.output)) out.appendChild(new Option(c.output, c.output));
    f.rname.value = c.name; f.output.value = c.output; f.decoder.value = c.decoder || 'auto'; f.omt_name.value = c.omt_name || '';
  } else {
    c = state.tiles[which].config; hasPass = state.has_passphrase[which];
    $('#dlgTitle').textContent = `Send ${which + 1}`;
    fillSources($('#srcSelect'), true);
    if (![...f.source.options].some(o => o.value === c.source)) f.source.appendChild(new Option(c.source + ' (not found)', c.source));
    f.name.value = c.name; f.source.value = c.source; f.codec.value = c.codec; f.backend.value = c.backend; f.preset.value = c.preset || 'p4';
    f.resolution.value = String(c.resolution); f.kbps.value = c.kbps; f.cbr.checked = c.cbr !== false; f.sound.value = c.sound; f.akbps.value = String(c.akbps || 192);
  }
  const use = $('#useDefault');
  use.title = state.default_host ? `Host ${state.default_host}, port ${state.default_port}, latency ${state.default_latency} ms (from General setup)` : 'No default listener IP is set yet (General setup)';
  f.host.value = c.host; f.port.value = c.port; f.streamid.value = c.streamid; f.latency.value = c.latency;
  f.passphrase.value = ''; f.passphrase.placeholder = hasPass ? 'stored (leave empty to keep)' : 'empty = none';
  f.passphrase.dataset.had = hasPass ? '1' : '';
  f.keylen.value = String(c.keylen || 16);
  $('#dlg').showModal();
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
      await api('PUT', '/api/receiver', { ...srt, name: f.rname.value, output: f.output.value, decoder: f.decoder.value, omt_name: f.omt_name.value, keylen: Number(f.keylen.value) });
    } else {
      await api('PUT', `/api/tiles/${editing + 1}`, { ...srt, name: f.name.value, source: f.source.value, codec: f.codec.value, backend: f.backend.value, preset: f.preset.value,
        resolution: Number(f.resolution.value), kbps: Number(f.kbps.value), cbr: f.cbr.checked, sound: f.sound.value, akbps: Number(f.akbps.value), keylen: Number(f.keylen.value) });
    }
    $('#dlg').close();
    refresh();
  } catch (e) { $('#dlgErr').textContent = e.message; }
};

for (const box of [$('#defHost'), $('#defPort'), $('#defLatency')]) {
  box.onchange = async () => {
    const msg = $('#defMsg');
    try {
      await api('PUT', '/api/defaults', { host: $('#defHost').value.trim(), port: Number($('#defPort').value), latency: Number($('#defLatency').value) });
      msg.textContent = 'Defaults saved.'; msg.className = 'prodMsg';
      for (const other of [$('#defHost'), $('#defPort'), $('#defLatency')]) other.dataset.bad = '';
    } catch (e) { msg.textContent = e.message; msg.className = 'prodMsg err'; box.dataset.bad = '1'; }
    refresh();
  };
  box.onkeydown = ev => { if (ev.key === 'Enter') box.blur(); };
}
$('#previewRate').onchange = async ev => {
  try { await api('PUT', '/api/preview-rate', { fps: Number(ev.target.value) }); }
  catch (e) { $('#probeLine').textContent = e.message; }
  ev.target.blur();
  refresh();
};
// ---- productions ----
let prodShown = '';
function renderProductions() {
  const p = state.production, list = $('#prodList');
  const key = JSON.stringify(p.list);
  if (list.dataset.key !== key) { // rebuilt only when the names change, so a selection stays
    const chosen = list.value;
    list.innerHTML = '';
    for (const n of p.list) list.appendChild(new Option(n, n));
    list.value = p.list.includes(chosen) ? chosen : p.current;
    list.dataset.key = key;
  }
  if (p.current !== prodShown) { // a production was saved or loaded: offer its name for the next save
    prodShown = p.current;
    list.value = p.current;
    $('#prodName').value = p.current;
  }
  $('#prodSub').textContent = p.current ? `Production: ${p.current}${p.changed ? ' · changed since it was saved' : ' · saved'}` : 'No production chosen';
  $('#prodSub').title = p.folder;
  $('#prodLoad').disabled = $('#prodDelete').disabled = !list.value;
}
function prodSay(text, bad) { const m = $('#prodMsg'); m.textContent = text; m.className = 'prodMsg' + (bad ? ' err' : ''); }
const activeStreams = () => state.tiles.filter(t => t.config.on).length + (state.recv.on ? 1 : 0);
async function prodDo(action, done) {
  try { await action(); prodSay(done); } catch (e) { prodSay(e.message, true); }
  await refresh();
}
$('#prodSave').onclick = () => {
  const name = $('#prodName').value.trim();
  if (!name) { prodSay('Enter a name for the production.', true); return; }
  const exists = state.production.list.some(n => n.toLowerCase() === name.toLowerCase());
  if (exists && !confirm(`Overwrite the stored production "${name}"?`)) return;
  prodDo(() => api('PUT', `/api/productions/${encodeURIComponent(name)}`, {}), `"${name}" saved.`);
};
$('#prodName').onkeydown = ev => { if (ev.key === 'Enter') $('#prodSave').click(); };
$('#prodLoad').onclick = () => {
  const name = $('#prodList').value;
  if (!name) return;
  const warn = [];
  if (activeStreams()) warn.push(`${activeStreams()} stream(s) are active and will be STOPPED.`);
  if (state.production.changed) warn.push(`The changes since "${state.production.current}" was saved are lost.`);
  if (!state.production.current) warn.push('The current setup is not stored as a production and will be replaced.');
  if (warn.length && !confirm(`Load "${name}"?\n\n${warn.join('\n')}`)) return;
  prodShown = null;
  prodDo(() => api('POST', `/api/productions/${encodeURIComponent(name)}/load`, {}), `"${name}" loaded. All streams are stopped.`);
};
$('#prodList').ondblclick = () => $('#prodLoad').click();
$('#prodList').onchange = () => { $('#prodLoad').disabled = $('#prodDelete').disabled = !$('#prodList').value; };
$('#prodDelete').onclick = () => {
  const name = $('#prodList').value;
  if (name && confirm(`Delete the stored production "${name}"?`)) prodDo(() => api('DELETE', `/api/productions/${encodeURIComponent(name)}`, {}), `"${name}" deleted.`);
};
$('#prodFolder').onclick = () => prodDo(() => api('POST', '/api/open-productions', {}), 'Folder opened.');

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
