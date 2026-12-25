'use strict';
// Camera control: box in General setup and its window (cameras.go). Uses $, el, api, sure, floatWindow of app.js and
// dataError of talk.js. States are always written out, never told by colour alone.
{
  const form = $('#camForm'), cams = [], pick = $('#camAdapter'), own = $('#camOwn');
  let st = null, adapters = '', busy = false, touched = false;
  const put = (n, text) => { if (n.textContent !== text) n.textContent = n.title = text; };
  const line = (id, kind, text) => { $(id).className = 'tyLine ' + kind; put($('span', $(id)), text); };
  for (let i = 0; i < 4; i++) {
    const box = el('div'), label = el('label', '', `Camera ${i + 1}`), addr = el('input'), state = el('div', 'tyLine');
    addr.maxLength = 15;
    addr.spellcheck = false;
    addr.placeholder = `192.168.1.${81 + i}`;
    label.append(addr);
    state.append(el('i'), el('span', '', '–'));
    box.append(label, state);
    $('#camAddrs').append(box);
    cams.push({ addr, state });
  }
  const timers = {};
  function note(id, text, bad, stay) {
    const n = $(id);
    n.textContent = n.title = text;
    n.className = 'gNote' + (bad ? ' err' : '');
    clearTimeout(timers[id]);
    if (!stay) timers[id] = setTimeout(() => { n.textContent = n.title = ''; }, bad ? 8000 : 2000);
  }

  const near = i => st.ways[i].way !== '';
  function camera(i) {
    const c = st.info.cams[i];
    if (!st.cameras[i]) return ['', 'not used'];
    if (!st.on) return ['', 'off'];
    if (!c.looked) return ['wait', 'looking'];
    if (!c.here) return ['bad', near(i) ? 'no answer' : 'other network'];
    return ['live', c.moving ? 'is moving' : 'answers'];
  }
  function verdict() {
    const l = st.link, used = [0, 1, 2, 3].filter(i => st.cameras[i]), list = f => used.filter(f).map(i => i + 1).join(', ');
    if (!st.on) return ['', 'off'];
    if (!used.length) return ['wait', 'no camera yet: enter its address with ⚙'];
    const far = list(i => st.info.cams[i].looked && !st.info.cams[i].here && !near(i));
    if (far) return ['bad', `camera ${far}: this PC is not in that network ⚙`];
    const silent = list(i => st.info.cams[i].looked && !st.info.cams[i].here), good = list(i => st.info.cams[i].here);
    if (silent) return ['bad', `camera ${silent} does not answer` + (good ? ` · on: ${good}` : '')];
    if (!st.has_link) return ['wait', 'no link yet: Data channel ⚙'];
    if (!l.connected) return ['bad', 'not connected' + (l.error ? ': ' + dataError(l.error) : '')];
    if (!(l.peers && l.peers.length)) return ['wait', 'the control room has camera control not switched on'];
    const moving = list(i => st.info.cams[i].moving), stops = used.reduce((n, i) => n + st.info.cams[i].stopped, 0);
    if (!good) return ['wait', 'looking for the cameras'];
    return ['live', moving ? `on, camera ${moving} is moving` : `on, camera ${good}` + (stops ? ` · safety stops: ${stops}` : '')];
  }
  function suggest(addr) { // a high number in the network of the camera
    const m = /^(\d+\.\d+\.\d+)\.\d+$/.exec(addr);
    if (!m) return '';
    let n = 250;
    while (st.cameras.includes(`${m[1]}.${n}`)) n--;
    return `${m[1]}.${n}`;
  }
  function render() {
    if (document.activeElement !== $('#camActive')) $('#camActive').checked = st.on;
    const now = verdict();
    line('#camLine', ...now);
    line('#camState', ...now);
    document.dispatchEvent(new CustomEvent('camstate', { detail: st }));
    if (!$('#camDlg').open) return;
    cams.forEach((c, i) => { const [kind, text] = camera(i); c.state.className = 'tyLine ' + kind; put($('span', c.state), text); });
    const used = [0, 1, 2, 3].filter(i => st.cameras[i]), far = used.filter(i => !near(i));
    if (!used.length) line('#camWay', '', 'enter the address of a camera first');
    else if (far.length) line('#camWay', 'bad', `camera ${far.map(i => i + 1).join(', ')}: this PC is not in that network, add an address below`);
    else line('#camWay', 'live', [...new Set(used.map(i => `${st.ways[i].way}, this PC is ${st.ways[i].own}`))].join(' · '));
    const key = JSON.stringify((st.adapters || []).map(k => [k.index, k.name, k.addrs]));
    if (st.adapters && key !== adapters) {
      adapters = key;
      const before = pick.value;
      pick.replaceChildren(...st.adapters.map(k => { const o = el('option', '', `${k.name} (${k.addrs.join(', ') || 'no address'})`); o.value = k.index; o.title = k.what; return o; }));
      const bare = st.adapters.find(k => !k.addrs.length); // most likely the one of the camera
      pick.value = st.adapters.some(k => String(k.index) === before) ? before : String((bare || st.adapters[0] || {}).index ?? '');
    }
    if (!touched) own.value = far.length ? suggest(st.cameras[far[0]]) : '';
    const need = far.length > 0, added = st.added || [];
    put($('#camAdded'), added.length ? `Added by this program: ${added.join(', ')}` : '');
    pick.disabled = own.disabled = busy || !need;
    $('#camAdd').disabled = busy || !need || !pick.value;
    $('#camDrop').disabled = busy || !added.length;
  }

  async function change(id, call, ok) {
    if (busy) return false;
    busy = true;
    render();
    try { st = await call(); touched = false; note(id, ok); return true; }
    catch (e) { note(id, e.message, true); return false; }
    finally { busy = false; render(); }
  }
  floatWindow($('#camDlg'), $('#camEdit'), () => { if (st) cams.forEach((c, i) => { c.addr.value = st.cameras[i]; }); touched = false; });
  own.addEventListener('input', () => { touched = true; });
  form.addEventListener('submit', ev => {
    ev.preventDefault();
    if (!st) return;
    change('#camNote', () => api('PUT', '/api/cameras', { cameras: cams.map(c => c.addr.value) }), '✓ saved');
  });
  $('#camAdd').addEventListener('click', () => {
    note('#camNote', 'checking, Windows asks for permission …', false, true);
    change('#camNote', () => api('POST', '/api/cameras/network', { adapter: Number(pick.value), addr: own.value }), '✓ added');
  });
  $('#camDrop').addEventListener('click', () => sure($('#camDrop'), () => {
    note('#camNote', 'Windows asks for permission …', false, true);
    change('#camNote', () => api('POST', '/api/cameras/network', { addr: '' }), '✓ removed');
  }));
  $('#camActive').addEventListener('change', async ev => {
    const box = ev.target, on = box.checked; // now: change() draws the old state first
    box.blur();
    if (!await change('#camSaved', () => api('PUT', '/api/cameras', { on }), '✓ saved')) box.checked = !on;
  });

  (async () => {
    for (;;) {
      const open = $('#camDlg').open;
      try {
        const now = await (await fetch('/api/cameras' + (open ? '?adapters' : ''))).json();
        if (!busy) { st = now; render(); }
      } catch { line('#camLine', 'bad', 'The program does not answer'); }
      await new Promise(r => setTimeout(r, open ? 300 : 500));
    }
  })();
}
