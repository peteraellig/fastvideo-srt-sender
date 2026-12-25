'use strict';
// Card «Talkback»: one sound device in, one out (talk.go, package talkback). The same file in receiver and sender.
// Uses $, el and api of app.js. States are always written out, never told by colour alone.
// What a lost connection means for the person at the desk; the exact words of the network are for the settings window.
function dataError(text) {
  const own = /^refused: (.*)/.exec(text) || /^(this is not the SRT Bridge.*)/.exec(text);
  if (/forbidden by its access permissions/.test(text)) return 'a firewall on this PC blocks the program'; // Windows error 10013
  return own ? own[1] : 'SRT Bridge does not answer';
}
{
  const card = $('#talkCard'), room = card.dataset.role === 'control';
  const other = room ? 'studio' : 'control room';
  let st = null, devices = { in: [], out: [] }, devicesAt = 0, drawn = '';

  const put = (node, text) => { if (node.textContent !== text) { node.textContent = text; node.title = text; } };
  const db = v => (v > 0 ? '+' : '') + v + ' dB';

  // ---- building ----
  const head = el('div', 'tbHead'), note = el('span', 'tbNote'), line = el('div', 'tbLine'), lineText = el('span');
  const title = el('h2', '', 'Talkback'), mute = el('button', 'tbMute');
  mute.type = 'button';
  const listen = el('button', 'tbListen');
  listen.type = 'button';
  line.append(el('i'), lineText);
  head.append(title, line, note, mute);
  if (room) { // the sender explains it in its general help
    const help = el('button', 'primary', 'Help');
    help.type = 'button';
    help.dataset.controlHelp = 'hc-talk';
    head.append(help);
  }

  function slider(label, min, max, step, show) {
    const row = el('label', 'tbSlider'), box = el('input'), value = el('span', 'tbValue');
    Object.assign(box, { type: 'range', min, max, step });
    box.addEventListener('input', () => put(value, show(Number(box.value))));
    row.append(el('span', '', label), box, value);
    return { row, box, value, show };
  }
  function meter() {
    const box = el('div', 'tbMeter'), bars = [], texts = [];
    for (const side of ['L', 'R']) {
      const track = el('div', 'tbTrack'), bar = el('i'), text = el('span', 'tbDb');
      track.append(bar);
      box.append(el('b', '', side), track, text);
      bars.push(bar);
      texts.push(text);
    }
    const off = el('strong', 'tbOff'); // covers both bars while nothing goes through
    box.append(off);
    return { box, bars, texts, off };
  }
  function side(caption, empty) {
    const box = el('div', 'tbSide'), sel = el('select'), label = el('label', '', caption), state = el('div', 'tbState'), m = meter();
    label.append(sel);
    box.append(label, state, m.box);
    return { box, sel, state, m, empty };
  }
  const input = side(room ? 'Microphone (to the studio)' : 'Input (answers of the crew, to the control room)', 'no microphone');
  const output = side(room ? 'Headphones (from the studio)' : 'Output (what the control room says)', 'no output');
  const inDB = slider('Volume', -40, 20, 1, db), outDB = slider('Volume', -40, 20, 1, db);
  const channels = el('select'), chRow = el('label', 'tbSlider');
  for (const [v, t] of [['lr', 'both, left and right apart'], ['1', 'input 1 on both sides'], ['2', 'input 2 on both sides']]) {
    const o = el('option', '', t);
    o.value = v;
    channels.append(o);
  }
  chRow.append(el('span', '', 'Channels'), channels);
  const kbps = slider('Bitrate', 32, 128, 8, v => v + ' kbit/s');
  input.box.append(inDB.row, chRow, kbps.row);
  const gate = slider('Gate', -90, -20, 1, v => v <= -90 ? 'off' : db(v)), gateState = el('span', 'tbGate');
  const test = el('button', 'ghost', 'Test tone'), facts = el('span', 'dim small tbFacts');
  test.type = 'button';
  output.box.append(outDB.row);
  if (room) output.box.append(gate.row);
  const last = el('div', 'tbLast');
  last.append(listen, test, gateState, facts);
  output.box.append(last);
  const sides = el('div', 'tbSides');
  sides.append(input.box, output.box);
  card.append(head, sides);
  // In the sender the card is a floating window: General setup has a box with the switch, the state and the button
  // that opens it. The program can be used while it is open; it is moved by its title line.
  const dlg = $('#talkDlg'), opener = $('#talkOpen');
  if (dlg) {
    const close = el('button', 'icon', '✕');
    close.type = 'button';
    close.title = 'Close, the talkback goes on';
    close.addEventListener('click', () => dlg.close());
    head.append(close);
    opener.addEventListener('click', () => { if (dlg.open) dlg.close(); else {
      const r = opener.getBoundingClientRect();
      dlg.show();
      if (!dlg.style.left) place(r.right - dlg.offsetWidth, r.bottom + 10 + dlg.offsetHeight <= innerHeight ? r.bottom + 10 : r.top - 10 - dlg.offsetHeight); // the first time below or above the button, then where it was
      else place(dlg.offsetLeft, dlg.offsetTop);
    } });
    dlg.addEventListener('keydown', ev => { if (ev.key === 'Escape') dlg.close(); });
    function place(x, y) { // always wholly reachable
      dlg.style.left = Math.max(0, Math.min(x, innerWidth - dlg.offsetWidth)) + 'px';
      dlg.style.top = Math.max(0, Math.min(y, innerHeight - dlg.offsetHeight)) + 'px';
    }
    addEventListener('resize', () => { if (dlg.open) place(dlg.offsetLeft, dlg.offsetTop); });
    head.addEventListener('pointerdown', ev => {
      if (ev.button || ev.target.closest('button')) return;
      const dx = ev.clientX - dlg.offsetLeft, dy = ev.clientY - dlg.offsetTop;
      const move = e => place(e.clientX - dx, e.clientY - dy);
      const end = () => { head.removeEventListener('pointermove', move); };
      head.setPointerCapture(ev.pointerId);
      head.addEventListener('pointermove', move);
      head.addEventListener('lostpointercapture', end, { once: true });
      ev.preventDefault();
    });
  }
  const active = $('#talkActive');
  // Two lines: the input with MUTED, the output with listening OFF.
  function showBox(kind, first, second, muted, quiet) {
    if (!active) return;
    $('#talkLine').className = 'tbLine ' + kind;
    $('#talkSecond').className = 'tbLine second ' + kind;
    put($('#talkLine span'), first);
    put($('#talkSecond span'), second);
    put($('#talkMuted'), muted ? '✕ MUTED' : '');
    put($('#talkQuiet'), quiet ? '✕ listening OFF' : '');
  }

  // ---- saving ----
  let timer = 0;
  function say(text, bad) {
    const where = active && !dlg.open ? $('#talkSaved') : note, plain = where === note ? 'tbNote' : 'gNote';
    note.textContent = '';
    if (active) $('#talkSaved').textContent = '';
    where.textContent = where.title = text;
    where.className = plain + (bad ? ' err' : '');
    clearTimeout(timer);
    timer = setTimeout(() => { where.textContent = ''; }, bad ? 6000 : 2000);
  }
  async function save(change) {
    try { st = await api('PUT', '/api/talkback', change); drawn = ''; render(); say('✓ saved'); }
    catch (e) { drawn = ''; if (st) render(); say(e.message, true); }
  }
  for (const [s, key] of [[input, 'in'], [output, 'out']]) {
    s.sel.addEventListener('change', () => {
      const d = devices[key].find(x => x.id === s.sel.value);
      save({ [key]: d || (s.sel.value ? st.config[key] : { id: '', name: '' }) });
    });
    s.sel.addEventListener('focus', loadDevices);
  }
  for (const [s, key] of [[inDB, 'in_db'], [outDB, 'out_db'], [gate, 'gate_db'], [kbps, 'kbps']]) {
    s.box.addEventListener('change', () => save({ [key]: Number(s.box.value) }));
  }
  channels.addEventListener('change', () => save({ channels: channels.value }));
  if (active) active.addEventListener('change', () => { active.blur(); save({ off: !active.checked }); });
  mute.addEventListener('click', () => { if (st) save({ muted: !st.config.muted }); });
  listen.addEventListener('click', () => { if (st) save({ listen_off: !st.config.listen_off }); });
  test.addEventListener('click', async () => {
    try { await api('POST', '/api/talkback/test'); say('left, then right'); } catch (e) { say(e.message, true); }
  });

  // ---- drawing ----
  async function loadDevices() {
    devicesAt = Date.now();
    try {
      const d = await (await fetch('/api/talkback/devices')).json();
      if (JSON.stringify(d) !== JSON.stringify(devices)) { devices = d; drawn = ''; }
    } catch { /* the next round tries again */ }
  }
  function fillDevices(s, list, now) {
    s.sel.replaceChildren();
    const add = (value, text) => { const o = el('option', '', text); o.value = value; s.sel.append(o); };
    add('', s.empty);
    for (const d of [...list].sort((a, b) => a.name.localeCompare(b.name))) add(d.id, d.name);
    const chosen = now.id || now.name;
    if (chosen && !list.some(d => d.id === now.id)) add(now.id || '?', now.name); // unplugged, or on another USB port
    s.sel.value = chosen ? now.id || '?' : '';
  }
  function setSlider(s, v) { if (document.activeElement !== s.box) s.box.value = v; put(s.value, s.show(Number(s.box.value))); }

  function render() {
    const c = st.config, l = st.link, now = JSON.stringify(c);
    if (now !== drawn) {
      drawn = now;
      fillDevices(input, devices.in, c.in);
      fillDevices(output, devices.out, c.out);
      channels.value = c.channels;
      setSlider(inDB, c.in_db); setSlider(outDB, c.out_db); setSlider(gate, c.gate_db); setSlider(kbps, c.kbps);
    }
    const hasIn = !!(c.in.id || c.in.name), hasOut = !!(c.out.id || c.out.name);
    const peers = (l && l.peers) || [];
    let kind = '', text;
    const broken = [[input, st.in, c.in], [output, st.out, c.out]].filter(([, s]) => s.state === 'error').map(([, s, d]) => `${d.name}: ${s.error}`);
    if (c.off) text = 'off: switch it on in General setup (active)';
    else if (!hasIn && !hasOut) { kind = active ? 'wait' : ''; text = active ? 'choose a sound device' : 'off: choose a sound device'; }
    else if (broken.length) { kind = 'bad'; text = broken.join(' · '); }
    else if (!st.has_link) { kind = 'wait'; text = room ? 'no link yet: paste it below, Connection to the studio' : 'no link yet: General setup, Data channel ⚙'; }
    else if (!l.connected) { kind = 'bad'; text = 'not connected' + (l.error ? ': ' + dataError(l.error) : ''); }
    else if (!peers.length) { kind = 'wait'; text = `connected to SRT Bridge, no ${other} with talkback yet`; }
    else { kind = 'live'; text = `connected to ${peers.join(', ')}`; }
    line.className = 'tbLine ' + kind;
    if (active) {
      if (document.activeElement !== active) active.checked = !c.off;
      const nameIn = hasIn ? 'in: ' + c.in.name : 'no microphone', nameOut = hasOut ? 'out: ' + c.out.name : 'no output';
      if (c.off) showBox('', 'off', '');
      else if (!hasIn && !hasOut) showBox('wait', 'no sound device yet', 'choose it with ⚙');
      else if (kind === 'live') showBox(kind, 'on · ' + nameIn, nameOut, hasIn && c.muted, hasOut && c.listen_off);
      else showBox(kind, kind === 'wait' && st.has_link ? 'waiting for the control room' : text, `${nameIn} · ${nameOut}`, hasIn && c.muted, hasOut && c.listen_off);
    }
    put(lineText, text);
    document.dispatchEvent(new CustomEvent('talkstate', { detail: st })); // for General setup (tally.js, control.js)

    mute.style.visibility = hasIn ? '' : 'hidden'; // keeps its place
    mute.className = 'tbMute' + (c.muted ? ' muted' : '');
    mute.setAttribute('aria-pressed', c.muted);
    put(mute, c.muted ? '✕ MUTED – click to talk' : '● Microphone open – mute');
    if (!room) put(mute, c.muted ? '✕ MUTED – click to open' : '● Input open – mute');

    const word = (s, has, on) => !has ? '–' : c.off ? 'switched off' : s.state === 'error' ? s.error : s.state === 'on' ? on : 'opening';
    put(input.state, word(st.in, hasIn, c.muted ? 'muted, nothing is sent' : st.sending ? `is sent to the ${other}` : 'works, nobody is listening'));
    listen.setAttribute('aria-pressed', c.listen_off);
    listen.className = 'tbListen' + (c.listen_off ? ' muted' : '');
    put(listen, c.listen_off ? '✕ Listening OFF' : '● Listening on');
    put(output.state, word(st.out, hasOut, c.listen_off ? 'switched off, nothing is played' : st.receiving ? `sound from the ${other}` : `works, nothing comes from the ${other}`));
    input.state.classList.toggle('err', st.in.state === 'error');
    output.state.classList.toggle('err', st.out.state === 'error');
    for (const [s, v, off] of [[input, st.in, hasIn && c.muted && '✕ MUTED'], [output, st.out, hasOut && c.listen_off && '✕ OFF']]) {
      s.m.box.classList.toggle('off', !!off);
      put(s.m.off, off || '');
      v.levels.forEach((x, i) => {
        s.m.bars[i].style.width = off ? 0 : Math.max(0, Math.min(100, (x + 60) / 60 * 100)) + '%';
        put(s.m.texts[i], off || x <= -60 ? '–' : x.toFixed(0) + ' dB');
      });
    }
    put(gateState, !room || c.gate_db <= -90 || !hasOut ? '' : `Gate  L ${st.gate_open[0] ? '● open' : '○ closed'}  ·  R ${st.gate_open[1] ? '● open' : '○ closed'}`);
    test.disabled = st.out.state !== 'on' || c.listen_off;
    listen.disabled = !hasOut;
    put(facts, !st.receiving ? '' : `buffer ${st.buffer_ms} ms · gaps ${st.empty + st.skipped}`);
  }

  (async () => {
    for (;;) {
      // General setup shows the state also while the window is closed
      if (card.offsetParent && Date.now() - devicesAt > 3000) loadDevices();
      try { st = await (await fetch('/api/talkback')).json(); render(); }
      catch { line.className = 'tbLine bad'; put(lineText, 'The program does not answer'); showBox('bad', 'The program does not answer', ''); }
      await new Promise(r => setTimeout(r, card.offsetParent ? 100 : 500));
    }
  })();
}
