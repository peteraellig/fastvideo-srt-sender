// Note and question about a newer version (update_windows.go). The question comes only at the program start; the button
// #updNote at the top stays as long as there is an update and has its place reserved, so nothing moves.
// This file is the same in fastvideo SRT sender, receiver and SRT Bridge.
(() => {
  const q = id => document.getElementById(id);
  const dlg = document.createElement('dialog');
  dlg.className = 'updDlg'; dlg.id = 'updDlg'; dlg.setAttribute('aria-labelledby', 'updTitle');
  dlg.innerHTML = `<h2 id="updTitle"></h2><p id="updAsk"></p><p id="updWarn"></p>
    <div class="updBar"><i id="updBar"></i></div><p id="updState" role="status"></p>
    <div class="updBtns"><a id="updNotes" target="_blank" rel="noopener">What's new</a><button type="button" id="updLater" autofocus></button><button type="button" class="primary" id="updInstall">Install</button></div>`;
  document.body.append(dlg);
  const put = (id, text) => { if (q(id).textContent !== text) q(id).textContent = text; };
  let st = null, timer = 0, sureUntil = 0;

  async function call(method, path, body) {
    const r = await fetch('/api/update' + path, method === 'GET' ? {} : { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}) });
    if (!r.ok) throw new Error((await r.text()).trim());
    return r.json();
  }

  function draw() {
    const note = q('updNote'), box = q('updAskStart'), info = q('updInfo');
    note.classList.toggle('on', st.available);
    note.tabIndex = st.available ? 0 : -1;
    put('updNote', st.available ? `↑ Update available ${st.version}` : '');
    if (box && document.activeElement !== box) box.checked = st.ask;
    if (info && !info.dataset.busy) put('updInfo', st.available ? `${st.version} available` : st.checked ? 'up to date' : 'not checked yet');
    if (!st.available) { if (dlg.open) dlg.close(); return; }
    const busy = st.phase !== '', mb = Math.max(1, Math.round(st.size / 1e6)), sure = Date.now() < sureUntil;
    put('updTitle', `New version ${st.version} found`);
    put('updAsk', st.install ? `Do you want to install it? This is version ${st.current}. The download has ${mb} MB, your settings stay.`
      : `This is version ${st.current}. The update can only be installed in the window of the program, on the PC it runs on.`);
    put('updWarn', st.install && st.active > 0 ? `⚠ ${st.active} connection(s) are active. The download needs bandwidth, and the installation stops all streams.` : '');
    q('updBar').style.width = (st.phase === 'download' ? st.percent : busy ? 100 : 0) + '%';
    put('updState', st.phase === 'download' ? `Loading … ${st.percent} %` : st.phase === 'confirm' ? 'Windows asks for permission. Until then everything goes on running.'
      : st.phase === 'leaving' ? 'The setup is running, this program ends now.' : st.error);
    q('updState').classList.toggle('bad', !busy && !!st.error);
    q('updNotes').hidden = !st.notes; if (st.notes) q('updNotes').href = st.notes;
    put('updLater', st.phase === 'download' ? 'Cancel' : 'Later');
    q('updLater').disabled = st.phase === 'confirm' || st.phase === 'leaving';
    q('updInstall').disabled = !st.install || busy;
    put('updInstall', st.active > 0 && sure && !busy ? 'Stop streams and install' : 'Install');
  }

  async function poll() {
    clearTimeout(timer);
    try {
      st = await call('GET', '');
      draw();
      if (st.show) { if (!dlg.open) dlg.show(); await call('POST', '/asked'); }
    } catch { /* the page itself says when the program does not answer */ }
    timer = setTimeout(poll, dlg.open ? 700 : st && st.checked ? 15000 : 2000);
  }

  q('updNote').onclick = () => { if (!st || !st.available) return; sureUntil = 0; draw(); if (!dlg.open) dlg.show(); poll(); };
  q('updLater').onclick = async () => {
    if (st.phase === 'download') { try { await call('POST', '/cancel'); } catch {} poll(); } else dlg.close();
  };
  // With running streams the button is pressed twice.
  q('updInstall').onclick = async () => {
    if (st.active > 0 && Date.now() >= sureUntil) { sureUntil = Date.now() + 8000; draw(); return; }
    sureUntil = 0;
    try { st = await call('POST', '/install'); draw(); } catch (e) { st.error = e.message; draw(); return; }
    poll();
  };
  dlg.addEventListener('keydown', ev => { if (ev.key === 'Escape' && !st.phase) dlg.close(); });
  if (q('updAskStart')) q('updAskStart').onchange = async ev => {
    const info = q('updInfo'); info.dataset.busy = 1;
    try { st = await call('PUT', '', { ask: ev.target.checked }); put('updInfo', 'saved'); }
    catch (e) { put('updInfo', e.message); ev.target.checked = st ? st.ask : true; }
    setTimeout(() => { delete info.dataset.busy; if (st) draw(); }, 2000);
  };
  poll();
})();
