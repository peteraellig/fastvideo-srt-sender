'use strict';
// Tally: what the control room has on air, in the title line and as a frame round the picture of the send tiles; and in
// General setup the boxes Data channel and Tally with their floating windows (tally.go, datachannel.go). The tiles only
// show it while the tally is active. Uses $, el, api, sure, floatWindow, state and tiles of app.js, dataError of
// talk.js. States are always written out, never told by colour alone.
{
  const word = ['OFF', '◐ PREVIEW', '● PROGRAM'], cls = ['off', 'prv', 'pgm'];
  const put = (node, text) => { if (node.textContent !== text) { node.textContent = text; node.title = text; } };
  const rtt = l => l.rtt_ms < 1 ? '< 1 ms' : `${Math.round(l.rtt_ms)} ms`;
  const lamps = [];
  let st = null, talk = null, usb = null, cams = null;

  for (let i = 0; i < 4; i++) {
    const label = el('label', '', `Camera ${i + 1}`), sel = el('select');
    for (let n = 0; n <= 16; n++) { const o = el('option', '', n ? `lamp ${n}` : 'no lamp'); o.value = n; sel.append(o); }
    label.append(sel);
    $('#tyLamps').append(label);
    lamps.push(sel);
  }

  function lampState(id, kind, text) { $(id).className = 'tyLine ' + kind; put($('span', $(id)), text); }

  // ---- drawing ----
  function renderTiles(lost) {
    tiles.forEach((tile, i) => {
      const own = state && state.tiles[i].config.tally_cam || 0, cam = own || i + 1; // 0 = the number of the tile, -1 = none
      const show = st && !st.off && cam > 0, now = show && st.valid && !lost ? st.states[cam - 1] : -1;
      const field = $('.tileTally', tile);
      field.hidden = !show;
      field.className = 'tileTally ' + (cls[now] || 'none');
      put(field, show ? `CAM ${cam}  ${word[now] || 'NO TALLY'}` : '');
      $('.preview', tile).dataset.tally = cls[now] || '';
    });
  }
  function render() {
    const l = st.link, here = l.connected && l.peers && l.peers.length;
    if (document.activeElement !== $('#tyActive')) $('#tyActive').checked = !st.off;
    renderTiles();

    // box Tally
    const used = st.lamps.filter(n => n).length, many = `${used} lamp${used === 1 ? '' : 's'}`;
    let mine;
    if (st.off) mine = ['', 'off'];
    else if (!st.bridge) mine = ['wait', 'no link yet: Data channel ⚙'];
    else if (!l.connected) mine = ['bad', 'not connected' + (l.error ? ': ' + dataError(l.error) : '')];
    else if (!here) mine = ['wait', 'no control room yet'];
    else if (!st.valid) mine = ['wait', 'the mixer of the control room is missing'];
    else if (usb && usb.set && !usb.connected) mine = ['bad', 'lamp transmitter: ' + (usb.error || 'not connected')];
    else if (!st.lamp_addr) mine = ['live', !usb ? 'on' : usb.set ? 'on, lamp transmitter connected' : 'on, no camera lamps'];
    else if (st.lamp_error) mine = ['bad', `CameraTally ${st.lamp_error}`];
    else if (st.lamp_ok) mine = ['live', `${many}, CameraTally connected`];
    else mine = ['wait', `${many}, waiting for CameraTally`];
    lampState('#tyLine', ...mine);
    renderChannel();
  }

  // The tally and the talkback have a connection each; the box tells of both together.
  function renderChannel() {
    const wanted = [];
    if (!st.off) wanted.push(['Tally', st.link]);
    if (talk && !talk.config.off && (talk.config.in.id || talk.config.in.name || talk.config.out.id || talk.config.out.name)) wanted.push(['Talkback', talk.link]);
    if (cams && cams.on && cams.cameras.some(a => a)) wanted.push(['Cameras', cams.link]);
    const lost = wanted.find(([, l]) => !l.connected), peers = [...new Set(wanted.flatMap(([, l]) => l.peers || []))];
    let now;
    if (!st.bridge) now = [wanted.length ? 'wait' : '', 'no link yet: paste it with ⚙'];
    else if (!wanted.length) now = ['', 'not needed: Tally, Camera control and Talkback are off'];
    else if (lost) now = ['bad', 'not connected' + (lost[1].error ? ': ' + dataError(lost[1].error) : '')];
    else if (!peers.length) now = ['wait', 'connected to SRT Bridge, no control room yet'];
    else now = ['live', `connected to ${peers.join(', ')}`];
    lampState('#dcLine', ...now);
    lampState('#dcState', ...now);
    put($('#dcBridge'), st.bridge || 'no link');
    for (const [name, id] of [['Tally', '#dcTally'], ['Talkback', '#dcTalk'], ['Cameras', '#dcCam']]) {
      const l = (wanted.find(w => w[0] === name) || [])[1];
      put($(id), !l ? 'not in use' : l.connected ? `connected · ${rtt(l)} there and back · ${l.connects} connection${l.connects === 1 ? '' : 's'} since the start`
        : 'not connected' + (l.error ? ' · ' + l.error : ''));
    }
    $('#dcRemove').disabled = !st.bridge;
    const hold = st.bridge ? 'stored, paste a new one to change it' : 'srtdata://…';
    if ($('#dcLink').placeholder !== hold) $('#dcLink').placeholder = hold;
  }
  document.addEventListener('talkstate', ev => { talk = ev.detail; if (st) renderChannel(); });
  document.addEventListener('camstate', ev => { cams = ev.detail; if (st) renderChannel(); }); // cameras.js

  // ---- settings ----
  const noteTimer = {};
  function note(id, text, bad) {
    const n = $(id);
    n.textContent = n.title = text;
    n.className = 'gNote' + (bad ? ' err' : '');
    clearTimeout(noteTimer[id]);
    noteTimer[id] = setTimeout(() => { n.textContent = n.title = ''; }, bad ? 6000 : 2000);
  }
  async function save(id, change) {
    try { st = await api('PUT', '/api/tally', change); render(); note(id, '✓ saved'); return true; }
    catch (e) { note(id, e.message, true); return false; }
  }

  $('#tyActive').addEventListener('change', async ev => {
    const box = ev.target;
    box.blur();
    if (!await save('#tySaved', { off: !box.checked })) box.checked = !box.checked;
  });

  const passHint = () => { $('#tyPass').value = ''; $('#tyPass').placeholder = st.has_pass ? 'set, type to change it' : 'only if there is a login'; };
  floatWindow($('#tyDlg'), $('#tyEdit'), () => {
    if (!st) return;
    $('#tyAddr').value = st.lamp_addr;
    $('#tyUser').value = st.lamp_user;
    passHint();
    lamps.forEach((s, i) => { s.value = st.lamps[i]; });
    $('#tyOther').open = !!st.lamp_addr;
    setTimeout(askLamps);
  });

  $('#tyOther').addEventListener('toggle', () => dispatchEvent(new Event('resize'))); // keeps the window on the screen
  floatWindow($('#tyHelpDlg'), $('#tyHelp'), () => {});

  // ---- lamps by USB (usblamps.go) ----
  const rows = new Map(), tests = [];
  let jobShown = -1;
  async function lampPost(what, body) {
    try { usb = await api('POST', '/api/lamps/' + what, body); renderLamps(); return true; }
    catch (e) { note('#tyNote', e.message, true); return false; }
  }
  for (let n = 1; n <= 4; n++) {
    const b = el('button', '', `Unit ${n}`);
    b.type = 'button';
    b.addEventListener('click', () => lampPost('test', { unit: n }));
    $('#usbTest').append(b);
    tests.push(b);
  }
  function lampRow(chip) {
    const row = el('div', 'usbRow'), text = el('div'), name = el('b'), more = el('span'), buttons = [];
    text.append(name, more);
    row.append(text);
    for (let n = 0; n <= 4; n++) {
      const b = el('button', '', n ? `Unit ${n}` : 'Transmitter');
      b.type = 'button';
      b.addEventListener('click', () => sure(b, () => lampPost('setup', { chip, unit: n })));
      row.append(b);
      buttons.push(b);
    }
    $('#usbList').append(row);
    return { row, name, more, buttons };
  }
  function renderLamps() {
    const job = usb.job;
    lampState('#usbLine', ...(!usb.set ? ['wait', 'no transmitter set up yet'] : !usb.connected ? ['bad', 'transmitter: ' + (usb.error || 'not connected')]
      : !usb.radio ? ['bad', 'transmitter connected, its radio does not start'] : ['live', 'transmitter connected']));
    $('#usbNone').hidden = usb.devices.length > 0;
    for (const [chip, r] of rows) if (!usb.devices.some(d => d.chip === chip)) { r.row.remove(); rows.delete(chip); }
    for (const d of usb.devices) {
      if (!rows.has(d.chip)) rows.set(d.chip, lampRow(d.chip));
      const r = rows.get(d.chip), mine = job.chip === d.chip;
      const battery = d.battery >= 0 ? ` · battery ${d.battery} %` : '';
      put(r.name, d.mine ? 'Transmitter in use' : d.kind === 'tx' ? 'Transmitter, not in use here' : d.kind === 'lamp' ? (d.unit ? `Lamp, unit ${d.unit}` : 'Lamp, not set up') + (d.board === 'matrix' ? ' · Matrix' : '') + battery : d.kind === '?' ? 'Device, looking …' : d.error ? 'Device, cannot be asked' : 'ESP32 with another program');
      const failed = mine && !job.running && job.error || d.error;
      put(r.more, mine && job.running ? `writing ${job.what}: ${job.percent} %` : `${d.port}` + (failed ? ` · ${failed}` : d.old ? ' · older firmware, set it up again' : d.kind === 'lamp' && d.unit && !d.paired ? ' · belongs to another transmitter' : ''));
      r.more.className = failed && !(mine && job.running) ? 'bad' : '';
      r.buttons.forEach((b, n) => {
        b.disabled = job.running || (n > 0 && (d.mine || !usb.set));
        b.className = b.dataset.word ? 'stop' : (n ? d.kind === 'lamp' && d.paired && d.unit === n : d.mine) ? 'now' : '';
      });
    }
    tests.forEach((b, i) => { b.disabled = !usb.connected; b.className = usb.test === i + 1 ? 'now stop' : ''; });
    if (jobShown < 0) jobShown = job.running ? job.n - 1 : job.n;
    if (job.n !== jobShown && !job.running) { jobShown = job.n; note('#tyNote', job.error ? 'not set up, see below' : `✓ ${job.what} is ready`, !!job.error); }
  }
  let asking = false;
  async function askLamps() {
    if (asking) return;
    asking = true;
    const open = $('#tyDlg').open;
    try { usb = await (await fetch('/api/lamps' + (open ? '?look' : ''))).json(); renderLamps(); if (st) render(); } catch { /* the line of the tally tells it */ }
    asking = false;
  }
  setInterval(askLamps, 500);
  $('#tyForm').addEventListener('submit', async ev => {
    ev.preventDefault();
    const user = $('#tyUser').value.trim(), pass = $('#tyPass').value;
    const ok = await save('#tyNote', { lamp_addr: $('#tyAddr').value, lamp_user: user, lamp_pass: pass, keep_pass: !pass && !!user, lamps: lamps.map(s => Number(s.value)) });
    if (ok) { $('#tyAddr').value = st.lamp_addr; passHint(); }
  });

  floatWindow($('#dcDlg'), $('#dcEdit'), () => { $('#dcLink').value = ''; });
  $('#dcForm').addEventListener('submit', async ev => {
    ev.preventDefault();
    const link = $('#dcLink').value.trim();
    if (!link) { note('#dcNote', 'paste the link first', true); return; }
    if (await save('#dcNote', { link })) $('#dcLink').value = '';
  });
  $('#dcRemove').addEventListener('click', () => sure($('#dcRemove'), () => save('#dcNote', { link: '' })));

  // ---- Show data: what comes and goes (GET /api/data, only while the window is open) ----
  const PING = 1, PONG = 2, PEERS = 3, ASK = 4, TALLY = 10, AUDIO = 20;
  const ALIVE = 30, OPEN = 31, DATA = 32, TAKEN = 33, END = 34, PACKET = 35, INFO = 36; // package camnet
  const kinds = [
    { text: '← Tally from the control room', on: 'tally', dir: true, types: [TALLY], rare: true },
    { text: '← Sound from the control room', on: 'talkback', dir: true, types: [AUDIO] },
    { text: '→ Sound to the control room', on: 'talkback', dir: false, types: [AUDIO] },
    { text: '← Camera commands (VISCA)', on: 'cameras', dir: true, types: [PACKET], rare: true },
    { text: '→ Answers of the cameras', on: 'cameras', dir: false, types: [PACKET], rare: true },
    { text: '⇄ Web page of the cameras', on: 'cameras', types: [OPEN, DATA, TAKEN, END], rare: true },
    { text: '⇄ Connection check, Tally', on: 'tally', types: [PING, PONG, PEERS, ASK] },
    { text: '⇄ Connection check, Talkback', on: 'talkback', types: [PING, PONG, PEERS, ASK] },
    { text: '⇄ Connection check, Cameras', on: 'cameras', types: [PING, PONG, PEERS, ASK, ALIVE, INFO] },
  ];
  for (const k of kinds) {
    const tr = el('tr');
    k.cells = [el('td', '', k.text), el('td'), el('td'), el('td'), el('td'), el('td')];
    tr.append(...k.cells);
    $('#ddRows').append(tr);
  }
  let samples = [], shown = -1;
  const ago = ms => ms < 0 ? 'never' : ms < 1000 ? 'now' : ms < 60000 ? `${Math.floor(ms / 1000)} s ago` : `${Math.floor(ms / 60000)} min ago`;
  function drawData(d) {
    const at = performance.now(), sums = kinds.map(k => {
      const flows = d[k.on].traffic.filter(f => k.types.includes(f.type) && (k.dir === undefined || f.in === k.dir));
      return { frames: flows.reduce((n, f) => n + f.frames, 0), bytes: flows.reduce((n, f) => n + f.bytes, 0), last: flows.length ? Math.min(...flows.map(f => f.ago_ms)) : -1 };
    });
    samples.push({ at, sums });
    while (samples.length > 2 && at - samples[0].at > 2500) samples.shift();
    const old = samples[0], span = (at - old.at) / 1000;
    kinds.forEach((k, i) => {
      const s = sums[i], c = d[k.on], per = v => span > 0.3 ? Math.max(0, (s[v] - old.sums[i][v]) / span) : 0;
      const flowing = s.last >= 0 && s.last < 1500;
      const say = !c.active ? 'not in use' : !c.link.connected ? '✕ not connected' : flowing ? '● data' : k.rare && s.frames ? '○ no change' : '○ nothing';
      k.cells[1].className = c.active && !c.link.connected ? 'bad' : flowing ? 'live' : '';
      [say, per('frames').toFixed(1), (per('bytes') * 8 / 1000).toFixed(1), String(s.frames), ago(s.last)].forEach((t, n) => put(k.cells[n + 1], t));
    });
    const line = (name, c) => `${name}: ` + (!c.active ? 'not in use' : !c.link.connected ? 'not connected' + (c.link.error ? ' · ' + c.link.error : '') : `${rtt(c.link)} there and back · ${c.link.late} dropped, too late`);
    put($('#ddTally'), line('Tally', d.tally));
    put($('#ddTalk'), line('Talkback', d.talkback));
    put($('#ddCam'), line('Cameras', d.cameras));
    const newest = d.events.length ? d.events[d.events.length - 1].n : 0;
    if (newest !== shown) {
      shown = newest;
      $('#ddLog').replaceChildren(...(d.events.length ? d.events.slice().reverse().map(e => el('div', '', `${e.at}  ${e.text}${e.times > 1 ? `  (${e.times}×)` : ''}`)) : [el('div', 'dim', 'nothing yet')]));
    }
  }
  let watching = false;
  async function watchData() {
    if (watching) return;
    watching = true;
    samples = [];
    while ($('#ddDlg').open) {
      try { drawData(await (await fetch('/api/data')).json()); } catch { put($('#ddTally'), 'The program does not answer'); }
      await new Promise(r => setTimeout(r, 250));
    }
    watching = false;
  }
  floatWindow($('#ddDlg'), $('#dcShow'), () => setTimeout(watchData));

  (async () => {
    for (;;) {
      try { st = await (await fetch('/api/tally')).json(); render(); }
      catch {
        renderTiles(true);
        for (const id of ['#tyLine', '#dcLine', '#dcState']) lampState(id, 'bad', 'The program does not answer');
      }
      await new Promise(r => setTimeout(r, 150));
    }
  })();
}
