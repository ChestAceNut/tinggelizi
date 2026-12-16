(() => {
  'use strict';
  const $ = (id) => document.getElementById(id);
  const start = $('mi-start');
  const refresh = $('mi-refresh');
  const reauth = $('mi-reauth');
  const reauthCancel = $('mi-reauth-cancel');
  const logout = $('mi-logout');
  const chip = $('mi-stage');
  const qr = $('mi-image');
  const list = $('mi-devices');
  const alert = $('mi-alert');
  const controlCard = $('mi-control');
  const nowTitle = $('mi-now-title');
  const nowState = $('mi-now-state');
  const miSeek = $('mi-seek');
  const miElapsed = $('mi-elapsed');
  const miTotal = $('mi-total');
  const miToggle = $('mi-toggle');
  const miLoop = $('mi-loop');
  const miVolume = $('mi-volume');
  const miVolumeValue = $('mi-volume-value');
  function paintVolumeValue() { if (miVolumeValue) miVolumeValue.textContent = `${Math.round(volumeLevel)}%`; miVolume.setAttribute('aria-valuetext', `${Math.round(volumeLevel)}%`); }

  // In-page modal (no browser prompt/alert/confirm anywhere). Appended
  // to body so snapshot-poll repaints of the device list never close it.
  function openModal(title) {
    document.querySelector('.mi-modal')?.remove();
    const backdrop = document.createElement('div');
    backdrop.className = 'source-modal mi-modal';
    backdrop.setAttribute('role', 'dialog');
    backdrop.setAttribute('aria-modal', 'true');
    backdrop.setAttribute('aria-label', title);
    const card = document.createElement('div');
    card.className = 'source-modal-card password-modal-card';
    const head = document.createElement('div');
    head.className = 'source-modal-head';
    const h = document.createElement('h2'); h.textContent = title;
    const closeBtn = document.createElement('button');
    closeBtn.type = 'button'; closeBtn.textContent = '✕ 关闭';
    closeBtn.setAttribute('aria-label', '关闭' + title);
    const body = document.createElement('div');
    const err = document.createElement('p');
    err.className = 'mi-modal-error'; err.hidden = true;
    head.append(h, closeBtn);
    card.append(head, body, err);
    backdrop.append(card);
    document.body.append(backdrop);
    let resolveClose;
    const closed = new Promise(r => { resolveClose = r; });
    const close = (value) => { backdrop.remove(); document.removeEventListener('keydown', onKey); resolveClose(value); };
    const onKey = (e) => { if (e.key === 'Escape') close(null); };
    document.addEventListener('keydown', onKey);
    closeBtn.addEventListener('click', () => close(null));
    backdrop.addEventListener('click', (e) => { if (e.target === backdrop) close(null); });
    return { body, err, close, closed,
      showError(msg) { err.textContent = msg; err.hidden = !msg; } };
  }
  function modalActions(modal, confirmLabel, onConfirm) {
    const row = document.createElement('div');
    row.className = 'mi-modal-actions';
    const cancel = document.createElement('button');
    cancel.type = 'button'; cancel.className = 'mi-quiet-button'; cancel.textContent = '取消';
    cancel.addEventListener('click', () => modal.close(null));
    const ok = document.createElement('button');
    ok.type = 'button'; ok.className = 'mi-primary'; ok.textContent = confirmLabel;
    ok.addEventListener('click', () => onConfirm(ok));
    row.append(cancel, ok);
    modal.body.append(row);
    return ok;
  }
  // Fetch the deduped lx user list, asking for the admin password in a
  // modal (once, saved server-side) when the server needs it.
  async function fetchLXUsers() {
    let r = await fetch('/api/auth/users');
    let d = await r.json().catch(() => ({}));
    while (r.status === 409 && d.needsAdminPassword) {
      const modal = openModal('洛雪管理员密码');
      const input = document.createElement('input');
      input.type = 'password'; input.className = 'mi-modal-input';
      input.autocomplete = 'current-password';
      modal.body.append(input);
      modalActions(modal, '确定', async (ok) => {
        if (!input.value) { modal.showError('请输入洛雪管理员密码'); return; }
        ok.disabled = true;
        const rr = await fetch('/api/auth/admin-password', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ password: input.value }) });
        const dd = await rr.json().catch(() => ({}));
        if (!rr.ok) { ok.disabled = false; modal.showError(dd.message || '洛雪管理员密码错误'); return; }
        modal.close(dd);
      });
      input.focus();
      const result = await modal.closed;
      if (!result) return null;
      d = result; r = { ok: true, status: 200 };
    }
    if (!r.ok) { alert.textContent = d.message || '无法读取洛雪用户列表'; return null; }
    return [...new Set((d.users || []).map(u => String(u).trim()).filter(Boolean))];
  }

  const getActions = new Set(['state', 'playback']);
  const voice = $('mi-voice');
  let voiceChanging = false;
  let account = { stage: 'signed_out', devices: [] };
  let me = null;
  const loadMe = () => fetch('/api/auth/me').then(async r => {
    const d = await r.json().catch(() => null);
    if (!r.ok && d?.revoked) {
      try { sessionStorage.setItem('tinggelizi-revoked', d.message || '洛雪账号已失效，已自动下线，请重新登录。'); } catch {}
      location.reload();
      return;
    }
    me = r.ok ? (d?.user || null) : null;
    window.dispatchEvent(new CustomEvent('tinggelizi-auth', { detail: me })); paint();
  }).catch(() => {});
  loadMe();
  // The server revalidates the lxserver account in the background;
  // polling identity here surfaces an auto-logout without a refresh.
  setInterval(loadMe, 30000);
  const accountChannel = typeof BroadcastChannel === 'function' ? new BroadcastChannel('tinggelizi-account') : null;
  let actionInFlight = false;
  let reading = false;
  let stateRequested = false;
  let accountEpoch = 0;
  let selectionEpoch = 0;
  let accountRevision = 0;
  let speakerRevision = 0;
  let timer;
  let pendingPoll;
  let playback = null;
  let polling = false;
  let playbackRetryTimer = 0;
  let playbackWanted = false;
  let volumeLevel = 30;
  let volumePendingUntil = 0;
  const clampVolume = (v) => Math.max(0, Math.min(100, Number(v) || 0));
  let lastTitle = '';
  let stateLoaded = false;
  let routedStep = '';
  // Share/transfer pickers are body-level modals (like openModal):
  // snapshot polls repaint only the device list, never the modal,
  // so selections survive polling. Saved sharing stays server-side
  // (bindings file); modal checkboxes are only an unsaved draft.
  // Onboarding step is derived only from the server account snapshot
  // (stage/devices/owner/sharedWith) + /api/auth/me identity: SSOT stays
  // server-side. sessionStorage only remembers a per-tab skip to local
  // playback, keyed by step so scan->bind prompts again.
  function onboardingStep() {
    if (!stateLoaded || !me) return '';
    const devices = account.devices || [];
    const accessible = devices.some(d => d.accessible || (d.owner && (me.admin || d.owner === me.name || (d.sharedWith || []).includes(me.name))));
    if (accessible) return 'done';
    if (account.syncing) return '';
    if (account.stage !== 'connected') return 'scan';
    return 'bind';
  }
  function paintOnboarding() {
    const step = onboardingStep();
    const box = $('mi-onboard');
    if (!box) return step;
    box.hidden = step === '' || step === 'done';
    if (box.hidden) return step;
    for (const li of box.querySelectorAll('.mi-steps li')) {
      li.dataset.active = String(li.dataset.step === step);
      li.dataset.done = String(step === 'bind' && li.dataset.step === 'scan');
    }
    const action = $('mi-onboard-action');
    const skip = $('mi-onboard-skip');
    if (skip) {
      const waiting = step === 'scan' && account.stage === 'waiting';
      skip.textContent = waiting ? '取消登录' : '本机播放';
      skip.disabled = actionInFlight;
      skip.onclick = waiting ? () => perform('logout') : () => {
        try { sessionStorage.setItem('tinggelizi.onboardingSkip', onboardingStep()); } catch {}
        routedStep = '';
        onboardingRouted = true;
        location.hash = '#online';
      };
    }
    const devices = account.devices || [];
    const unbound = devices.find(d => !d.owner);
    if (step === 'scan') {
      $('mi-onboard-title').textContent = account.stage === 'waiting' ? '米家 App 扫一扫' : '扫码登录米家';
      action.textContent = account.stage === 'waiting' ? '等待扫码' : '获取登录二维码';
      action.disabled = actionInFlight || account.stage === 'waiting';
      action.onclick = () => perform('start');
    } else {
      $('mi-onboard-title').textContent = unbound ? `绑定 ${unbound.name}` : '暂无音箱';
      action.textContent = unbound ? '绑定给我' : '刷新设备';
      action.disabled = actionInFlight || !unbound;
      action.onclick = () => unbound
        ? document.querySelector(`[data-bind-id="${CSS.escape(unbound.id)}"]`)?.click()
        : perform('refresh');
    }
    return step;
  }
  let onboardingRouted = false;
  function routeOnboarding(step) {
    if (!step) return;
    if (step === 'done') {
      // Only leave the device page if the user is still on it; never
      // hijack navigation the user made elsewhere.
      if (routedStep && location.hash === '#mihome') location.hash = '#online';
      routedStep = '';
      onboardingRouted = true;
      return;
    }
    // Redirect at most once, on initial load. Polling snapshots and
    // step changes (scan -> bind) must never pull the user back after
    // they navigate to another page; skip choice persists per session.
    if (onboardingRouted) return;
    onboardingRouted = true;
    let skipped = '';
    try { skipped = sessionStorage.getItem('tinggelizi.onboardingSkip') || ''; } catch {}
    if (skipped) return;
    if (location.hash !== '#mihome') location.hash = '#mihome';
    routedStep = step;
  }
  let sendVolume;

  async function request(action, options = {}) {
    const { signal, body } = options;
    const response = await fetch(`/api/mihome/${action}`, {
      method: getActions.has(action) ? 'GET' : 'POST',
      credentials: 'same-origin', cache: 'no-store', signal,
      headers: body ? { 'Content-Type': 'application/json' } : undefined,
      body: body ? JSON.stringify(body) : undefined
    });
    const data = await response.json();
    if (!response.ok) {
      const error = new Error(data.message || '设备请求失败');
      error.status = response.status;
      throw error;
    }
    return data;
  }

  function clock(ms) {
    const total = Math.max(0, Math.floor((Number(ms) || 0) / 1000));
    const pad = (value) => String(value).padStart(2, '0');
    return `${pad(Math.floor(total / 60))}:${pad(total % 60)}`;
  }

  function selectedDevice() { return (account.devices || []).find(d => d.id === account.selected) || null; }
  function paintControl() {
    voice.checked = voiceChanging ? voice.checked : account.voice !== false;
    $('mi-voice-note').textContent = (!stateLoaded || account.syncing) ? '加载中…' : account.voiceMessage || (account.voiceRunning ? '运行中' : account.voice === false ? '已关闭' : '待音箱');
    const selected = Boolean(account.selected);
    controlCard.hidden = !selected;
    if (!selected) return;
    const status = playback;
    nowTitle.textContent = status?.title || lastTitle || (status?.status === 1 ? '播放中' : '暂无播放');
    nowState.textContent = selectedDevice()?.presence === 'offline' ? '离线' : !status ? '状态未知' : status.status === 1 ? '播放中' : status.status === 2 ? '已暂停' : '待机';
    miToggle.textContent = status?.status === 1 ? '暂停' : '播放';
    const duration = status?.durationMs || 0;
    const position = status?.positionMs || 0;
    miSeek.max = duration > 0 ? duration : 1;
    miSeek.disabled = duration <= 0;
    miSeek.value = Math.min(position, duration || position);
    miElapsed.textContent = clock(position);
    miTotal.textContent = duration > 0 ? clock(duration) : '—';
    miSeek.style.setProperty('--fill', `${duration > 0 ? 100 * position / duration : 0}%`);
    if (status && Number.isFinite(status.queueLoopType)) miLoop.value = String(status.queueLoopType);
    else if (status && Number.isFinite(status.loopType)) miLoop.value = String(status.loopType);
    if (status && Number.isFinite(status.volume) && Date.now() > volumePendingUntil) volumeLevel = clampVolume(status.volume);
    miVolume.value = volumeLevel;
    paintVolumeValue();
    if (status?.title) lastTitle = status.title;
  }

  function paint() {
    const step = onboardingStep();
    const onboarding = step === 'scan' || step === 'bind';
    // Single entry per action: during onboarding the banner owns QR/bind/
    // refresh; the account card (refresh/logout/reauth) returns when done.
    // Reauth keeps the account card so its cancel stays reachable; the QR
    // itself lives in the banner, so no duplicate QR entry either way.
    const accountCard = $('mi-account-card');
    if (accountCard) accountCard.hidden = onboarding && account.reauthorizing !== true;
    const devicesCard = $('mi-devices-card');
    if (devicesCard) devicesCard.hidden = step === 'scan';
    // One QR node and one alert node, relocated to whichever single
    // section is visible (banner during onboarding, account card after).
    const qrBox = $('mi-qr');
    const host = onboarding ? $('mi-onboard') : accountCard;
    if (qrBox && host && qrBox.parentElement !== host) host.append(qrBox);
    if (alert && host && alert.parentElement !== host) host.append(alert);
    const waiting = account.stage === 'waiting';
    const connected = account.stage === 'connected';
    const reauthorizing = connected && account.reauthorizing === true;
    const showQR = waiting || reauthorizing;
    const devices = account.devices || [];
    chip.dataset.stage = reauthorizing ? 'reauthorizing' : account.stage;
    chip.textContent = !stateLoaded || (account.syncing && !devices.length) ? '加载中' : reauthorizing ? '更新授权中' : { signed_out: '未登录', waiting: '等待扫码', connected: '已登录', expired: '已失效', error: '未完成' }[account.stage];
    $('mi-qr').hidden = !showQR;
    const src = `/api/mihome/qr?v=${encodeURIComponent(account.expires || '')}`;
    if (showQR && qr.getAttribute('src') !== src) qr.setAttribute('src', src);
    if (!showQR) qr.removeAttribute('src');
    qr.alt = reauthorizing ? '更新米家授权二维码' : '米家登录二维码';
    start.hidden = !stateLoaded || account.syncing || connected || waiting;
    logout.hidden = !connected && !waiting;
    logout.textContent = waiting ? '取消登录' : '退出米家';
    refresh.hidden = !connected;
    reauth.hidden = !connected || account.networkReauthRequired !== true || reauthorizing;
    reauthCancel.hidden = !reauthorizing;
    for (const button of [start, refresh, reauth, reauthCancel, logout]) button.disabled = actionInFlight;
    $('mi-count').textContent = devices.length ? `${devices.length} 台` : '';
    $('mi-empty').hidden = devices.length > 0;
    $('mi-empty').textContent = !stateLoaded || account.syncing ? '加载中…' : account.message ? '设备同步失败' : '暂无音箱';
    const focusedID = list.contains(document.activeElement) ? document.activeElement.dataset.deviceId : null;
    window.tinggeliziMarquee?.cleanup(list);
    list.replaceChildren(...devices.map((device) => {
      const item = document.createElement('li');
      item.className = 'mi-device';
      const selected = device.id === account.selected;
      item.dataset.selected = String(selected);
      const content = document.createElement('div');
      content.className = 'mi-device-info';
      const name = document.createElement('strong');
      name.textContent = device.name;
      const model = document.createElement('small');
      model.textContent = [device.hardware, device.model, device.presence === 'online' ? '在线' : device.presence === 'offline' ? '离线' : '状态未知'].filter(Boolean).join(' · ') || '型号未上报';
      const net = document.createElement('div');
      net.className = 'mi-device-net';
      // Offline/unknown: hide the whole network row (IP/MAC/WiFi/signal),
      // never show cached values or 未获取 placeholders.
      const live = device.presence === 'online';
      net.hidden = !live;
      for (const [label, value] of live ? [['IP', device.ip], ['MAC', device.mac], ['WiFi', device.ssid], ['信号', device.signal ? device.signal + ' dBm' : '']] : []) {
        const cell = document.createElement('span');
        const key = document.createElement('b'); key.textContent = label;
        cell.append(key, document.createTextNode(value || '未获取'));
        net.append(cell);
      }
      const bindRow = document.createElement('div');
      bindRow.className = 'mi-bind-row';
      const bindLine = document.createElement('span');
      bindLine.className = 'mi-bind-chip song-marquee marquee-auto';
      const bindText = device.owner ? `绑定者：${device.owner}${device.sharedWith?.length ? ' · 已共享：' + device.sharedWith.join('、') : device.accessible && me && device.owner !== me.name ? ' · 已共享给我' : ' · 未共享'}` : '未绑定';
      if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(bindLine, bindText);
      else { bindLine.textContent = bindText; bindLine.title = bindText; }
      const bindBtns = document.createElement('div');
      bindBtns.className = 'mi-bind-btns';
      bindRow.append(bindLine, bindBtns);
      const mkBtn = (label, fn, primary = false) => { const b = document.createElement('button'); b.type = 'button'; b.className = primary ? 'mi-primary' : 'mi-quiet-button'; b.textContent = label; b.addEventListener('click', fn); bindBtns.append(b); return b; };
      const bindingCall = async (body, modal = null) => {
        const r = await fetch('/api/mihome/bindings', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
        const d = await r.json().catch(() => ({}));
        if (!r.ok) { const msg = d.message || '绑定操作失败'; if (modal) modal.showError(msg); else alert.textContent = msg; return false; }
        readState();
        return true;
      };
      if (!device.owner) { const b = mkBtn('绑定给我', () => bindingCall({ action: 'bind', deviceId: device.id }), true); b.dataset.bindId = device.id; b.hidden = step === 'bind'; }
      if (me && (me.admin || device.owner === me.name)) {
        mkBtn('共享设置', async () => {
          const all = await fetchLXUsers();
          if (!all) return;
          const users = all.filter(u => u !== device.owner);
          const modal = openModal('共享设置');
          if (!users.length) {
            const empty = document.createElement('p');
            empty.textContent = '暂无可共享账号';
            modal.body.append(empty);
            modalActions(modal, '确定', () => modal.close(null));
            return;
          }
          const selected = new Set((device.sharedWith || []).filter(u => users.includes(u)));
          const listBox = document.createElement('div');
          listBox.className = 'mi-user-picker';
          for (const u of users) {
            const label = document.createElement('label');
            const box = document.createElement('input');
            box.type = 'checkbox'; box.value = u;
            box.checked = selected.has(u);
            box.addEventListener('change', () => {
              if (box.checked) selected.add(u); else selected.delete(u);
            });
            label.append(box, document.createTextNode(' ' + u));
            listBox.append(label);
          }
          modal.body.append(listBox);
          modalActions(modal, '保存共享', async (btn) => {
            btn.disabled = true;
            if (await bindingCall({ action: 'share', deviceId: device.id, users: [...selected] }, modal)) modal.close(true);
            else btn.disabled = false;
          });
        });
        mkBtn('转让', async () => {
          const all = await fetchLXUsers();
          if (!all) return;
          const users = all.filter(u => u !== device.owner && u !== me?.name);
          const modal = openModal('转让音箱');
          if (!users.length) {
            const empty = document.createElement('p');
            empty.textContent = '暂无可转让账号';
            modal.body.append(empty);
            modalActions(modal, '确定', () => modal.close(null));
            return;
          }
          let picked = '';
          const listBox = document.createElement('div');
          listBox.className = 'mi-user-picker';
          for (const u of users) {
            const label = document.createElement('label');
            const radio = document.createElement('input');
            radio.type = 'radio'; radio.name = 'mi-transfer-user'; radio.value = u;
            radio.addEventListener('change', () => { picked = u; ok.disabled = false; });
            label.append(radio, document.createTextNode(' ' + u));
            listBox.append(label);
          }
          modal.body.append(listBox);
          const ok = modalActions(modal, '确认转让', async (btn) => {
            if (!picked) return;
            btn.disabled = true;
            if (await bindingCall({ action: 'transfer', deviceId: device.id, to: picked }, modal)) modal.close(picked);
            else btn.disabled = false;
          });
          ok.disabled = true;
        });
        mkBtn('解绑', () => {
          const modal = openModal('解绑音箱');
          const text = document.createElement('p');
          text.textContent = '确定解绑？';
          modal.body.append(text);
          modalActions(modal, '确定解绑', async (btn) => {
            btn.disabled = true;
            if (await bindingCall({ action: 'unbind', deviceId: device.id }, modal)) modal.close(true);
            else btn.disabled = false;
          });
        });
      }
      content.append(name, model);
      if (device.ip || device.mac || device.ssid || device.signal) content.append(net);
      content.append(bindRow);
      const choose = document.createElement('button');
      choose.type = 'button';
      choose.className = 'mi-pick';
      choose.dataset.deviceId = device.id;
      choose.textContent = selected ? '已选' : '设为目标';
      choose.setAttribute('aria-label', `${choose.textContent}：${device.name}`);
      choose.setAttribute('aria-pressed', String(selected));
      choose.disabled = actionInFlight;
      choose.hidden = !device.owner;
      choose.addEventListener('click', () => perform('select', { id: device.id }));
      item.append(content, choose);
      return item;
    }));
    if (focusedID) [...list.querySelectorAll('button')].find((button) => button.dataset.deviceId === focusedID)?.focus({ preventScroll: true });
    paintControl();
    routeOnboarding(paintOnboarding());
    window.dispatchEvent(new CustomEvent('mihome-voice', { detail: { desired: account.voice !== false, running: Boolean(account.voiceRunning) } }));
    window.dispatchEvent(new CustomEvent('mihome-selection', { detail: devices.find((device) => device.id === account.selected) ?? null }));
  }

  function accept(next) {
    if (Number.isSafeInteger(next.revision)) {
      if (next.revision < accountRevision) return;
      accountRevision = next.revision;
      speakerRevision = Math.max(speakerRevision, accountRevision);
    }
    const changed = next.selected !== account.selected;
    const stageChanged = next.stage !== account.stage;
    const authChanged = Number(next.authGeneration || 0) !== Number(account.authGeneration || 0);
    account = next;
    stateLoaded = true;
    if (changed || stageChanged || authChanged) {
      speakerRevision = Math.max(speakerRevision, accountRevision);
      selectionEpoch++;
      clearTimeout(sendVolume);
      playback = null; lastTitle = '';
    }
    alert.textContent = next.syncing ? '' : next.message || '';
    paint();
    if (next.syncing && account.selected) setTimeout(pollPlayback, 800);
    if (changed || stageChanged || authChanged) {
      window.dispatchEvent(new CustomEvent('mihome-playback', { detail: null }));
      if (account.selected) {
        setTimeout(pollPlayback, 250);
      }
    }
  }

  function acceptSnapshot(detail) {
    if (!account.selected || detail?.selectedDevice !== account.selected) return false;
    if (Number.isSafeInteger(detail.queueRevision)) {
      if (detail.queueRevision < speakerRevision) return false;
      speakerRevision = detail.queueRevision;
    }
    return true;
  }

  function setPlayback(status) {
    if (status && !acceptSnapshot(status)) return;
    playback = status && typeof status === 'object' ? status : null;
    if (playback && Number.isFinite(playback.volume)) {
      volumeLevel = clampVolume(playback.volume);
      window.dispatchEvent(new CustomEvent('speaker-volume', { detail: { value: volumeLevel, origin: 'status' } }));
    }
    if (playback?.title) lastTitle = playback.title;
    // Dispatch first: the player clock reconciles positionMs in place,
    // so the device page paints the same monotonic position.
    window.dispatchEvent(new CustomEvent('mihome-playback', { detail: playback }));
    paintControl();
  }

  async function pollPlayback() {
    if (polling || actionInFlight || pendingPoll || reading) { playbackWanted = true; return; }
    playbackWanted = false;
    if (!account.selected) { setPlayback(null); return; }
    const selected = account.selected;
    const epoch = selectionEpoch;
    polling = true;
    try {
      const sentAt = performance.now();
      const status = await request('playback');
      if (status && typeof status === 'object') status._rttMs = performance.now() - sentAt;
      if (epoch !== selectionEpoch || account.selected !== selected) return;
      if (status.selectedDevice && status.selectedDevice !== selected) { readState(); return; }
      const wasOffline = selectedDevice() && selectedDevice().presence !== 'online';
      setPlayback(status);
      alert.textContent = '';
      if (wasOffline) readState(); // server marked it online again
    } catch (error) {
      if (epoch !== selectionEpoch) return;
      if (error.status === 401) {
        setPlayback(null);
        setTimeout(readState, 0); // Re-sync so an expired sign-in hides the controls.
      } else if (error.status === 409) {
        // Startup sync holds the session lock; retry soon instead of
        // blanking playback until the next 2.5s interval.
        clearTimeout(playbackRetryTimer);
        playbackRetryTimer = setTimeout(pollPlayback, 600);
      } else {
        // Status poll failed: speaker may be offline. Clear playback and
        // re-read state so presence downgrades instead of staying 在线.
        setPlayback(null);
        alert.textContent = error.message;
        readState();
        clearTimeout(playbackRetryTimer);
        playbackRetryTimer = setTimeout(pollPlayback, 1000);
      }
    } finally {
      polling = false;
      if (playbackWanted) { playbackWanted = false; setTimeout(pollPlayback, 60); }
    }
  }

  function explain(error) {
    alert.textContent = error instanceof TypeError || error instanceof SyntaxError
      ? '无法连接服务。'
      : error.message;
  }

  async function control(action, value = 0, seed = false, deviceId = account.selected || '') {
    try {
      if (action === 'play' || action === 'prev' || action === 'next') {
        window.dispatchEvent(new CustomEvent('mihome-speaker-intent'));
      }
      const result = await request('control', { body: { action, value, seed, deviceId } });
      if (acceptSnapshot(result)) window.dispatchEvent(new CustomEvent('speaker-queue', { detail: result }));
      setTimeout(pollPlayback, 60);
      return result;
    } catch (error) {
      if (error.status === 401 || error.status === 409 || error.status === 503) readState();
      throw error;
    }
  }

  async function performControl(action, value = 0, deviceId = account.selected || '') {
    try { await control(action, value, false, deviceId); }
    catch (error) { explain(error); }
  }

  function schedule() {
    if ((account.stage !== 'waiting' && account.reauthorizing !== true) || timer || pendingPoll || actionInFlight) return;
    if (Date.now() >= account.expires + 1500) {
      if (account.reauthorizing !== true) {
        accept({ stage: 'expired', devices: [], message: '二维码已过期，请重新获取。' });
        return;
      }
    }
    timer = setTimeout(() => { timer = undefined; poll(); }, 1400);
  }

  async function poll() {
    const current = new AbortController();
    pendingPoll = current;
    try {
      const next = await request('poll', { signal: current.signal });
      if (pendingPoll === current) accept(next);
    } catch (error) {
      if (pendingPoll === current) explain(error);
    } finally {
      if (pendingPoll === current) {
        pendingPoll = undefined; schedule();
        if (stateRequested) readState();
      }
    }
  }

  async function perform(action, body) {
    if (actionInFlight) return;
    actionInFlight = true;
    accountEpoch++;
    if (action === 'logout') {
      clearTimeout(timer);
      timer = undefined;
      pendingPoll?.abort();
      pendingPoll = undefined;
    }
    paint();
    try {
      accept(await request(action, { body }));
      accountChannel?.postMessage({ type: 'account-changed' });
    }
    catch (error) { explain(error); }
    finally {
      actionInFlight = false; paint(); schedule();
      if (stateRequested) readState();
    }
  }

  async function readState() {
    if (reading || actionInFlight || pendingPoll) { stateRequested = true; return; }
    reading = true;
    stateRequested = false;
    const epoch = accountEpoch;
    try {
      const next = await request('state');
      if (epoch === accountEpoch && !actionInFlight && !pendingPoll) { accept(next); schedule(); }
    } catch (error) {
      if (epoch === accountEpoch && error.status === 409) setTimeout(readState, 600);
      else if (epoch === accountEpoch && !actionInFlight && stateLoaded) explain(error);
    } finally {
      reading = false;
      if (stateRequested && !actionInFlight && !pendingPoll) readState();
      else if (playbackWanted) { playbackWanted = false; setTimeout(pollPlayback, 60); }
    }
  }

  accountChannel?.addEventListener('message', (event) => {
    if (event.data?.type !== 'account-changed') return;
    fetch('/api/auth/me').then(r => r.ok ? r.json() : null).then(d => {
      me = d?.user || null;
      window.dispatchEvent(new CustomEvent('tinggelizi-auth', { detail: me }));
      paint();
    }).catch(() => {});
    readState();
  });

  voice.addEventListener('change', async () => {
    voiceChanging = true; voice.disabled = true;
    try { await perform('voice', { enabled: voice.checked }); }
    finally { voiceChanging = false; voice.disabled = false; paintControl(); }
  });

  start.addEventListener('click', () => perform('start'));
  refresh.addEventListener('click', () => perform('refresh'));
  reauth.addEventListener('click', () => perform('reauth'));
  reauthCancel.addEventListener('click', () => perform('cancel-reauth'));
  logout.addEventListener('click', () => perform('logout'));
  miToggle.addEventListener('click', () => {
    const action = playback?.status === 1 ? 'pause' : 'play';
    if (playback) { playback = { ...playback, status: action === 'play' ? 1 : 2 }; paintControl(); }
    performControl(action);
  });
  $('mi-prev').addEventListener('click', () => performControl('prev'));
  $('mi-next').addEventListener('click', () => performControl('next'));
  miLoop.addEventListener('change', () => { window.dispatchEvent(new CustomEvent('tinggelizi-loop-mode', { detail: Number(miLoop.value) })); performControl('loop', Number(miLoop.value)); });
  miSeek.addEventListener('input', () => {
    miElapsed.textContent = clock(miSeek.value);
    miSeek.style.setProperty('--fill', `${100 * Number(miSeek.value) / Math.max(1, Number(miSeek.max))}%`);
  });
  miSeek.addEventListener('change', () => {
    if (!miSeek.disabled) {
      if (playback) { playback = { ...playback, positionMs: Math.round(Number(miSeek.value)) }; paintControl(); }
      performControl('seek', Math.round(Number(miSeek.value)));
    }
  });
  miVolume.addEventListener('input', () => {
    volumeLevel = clampVolume(miVolume.value);
    volumePendingUntil = Date.now() + 1500;
    paintVolumeValue();
    window.dispatchEvent(new CustomEvent('speaker-volume', { detail: { value: volumeLevel, origin: 'device' } }));
    clearTimeout(sendVolume);
    const deviceId = account.selected || '';
    sendVolume = setTimeout(() => performControl('volume', volumeLevel, deviceId), 260);
  });
  qr.addEventListener('error', () => {
    if (account.stage === 'waiting') alert.textContent = '二维码未加载。';
    else if (account.reauthorizing) alert.textContent = '二维码未加载。';
  });
  window.addEventListener('speaker-volume', (event) => {
    const { value, origin } = event.detail || {};
    if (origin !== 'bottom' || !Number.isFinite(value)) return;
    volumeLevel = clampVolume(value); volumePendingUntil = Date.now() + 1500;
    miVolume.value = volumeLevel;
    paintVolumeValue();
  });
  window.addEventListener('mihome-open', () => { readState(); pollPlayback(); });
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') { readState(); pollPlayback(); }
  });
  setInterval(() => {
    if (document.visibilityState !== 'visible') return;
    readState().finally(() => {
      // Always poll the selected speaker: voice/external playback must
      // reach the bottom bar even from other pages in local output.
      if (account.selected) pollPlayback();
    });
  }, 2500);

  window.MiHome = {
    control,
    acceptSnapshot,
    refreshState: readState,
    refreshPlayback: pollPlayback,
    get selected() { return account.selected || ''; },
    onboardingStep
  };

  readState();
})();
