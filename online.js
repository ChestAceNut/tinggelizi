(() => {
  'use strict';
  const $ = (id) => document.getElementById(id);
  const query = $('lx-query');
  const searchButton = $('lx-search');
  const status = $('lx-status');
  const empty = $('lx-empty');
  const songs = $('lx-songs');
  const playAll = $('lx-play-all');
  const searchStorageKey = 'tinggelizi.online.search';
  let currentSongs = [];
  let restoredBase = '';
  const searchAlert = $('lx-search-alert');
  const baseInput = $('lx-base');
  const baseSave = $('lx-base-save');
  const baseHint = $('lx-base-hint');
  const sourceCount = $('lx-source-count');
  const sourceList = $('lx-sources');
  const sourceAlert = $('lx-source-alert');
  const refreshButton = $('lx-source-refresh');
  const adminPasswordInput = $('lx-admin-password');
  const importURL = $('lx-import-url');
  const importButton = $('lx-import');
  const uploadScript = $('lx-import-script');
  const uploadButton = $('lx-upload');
  const fileInput = $('lx-import-file');
  const fileButton = $('lx-file-button');
  const fileName = $('lx-file-name');
  const platforms = [...document.querySelectorAll('.lx-platforms button')];
  const labels = { kw: '酷我', wy: '网易云', tx: 'QQ 音乐', kg: '酷狗', mg: '咪咕' };
  let searchSeq = 0;
  const pagination = $('lx-pagination');
  const previousPage = $('lx-prev');
  const nextPage = $('lx-next');
  const pageLabel = $('lx-page');
  const resultsBox = document.querySelector('.lx-results');
  // Pagination jumps back to the top: reset the inner list scroller
  // and the page itself, so the new page starts at its first row.
  function scrollOnlineTop() {
    if (resultsBox) resultsBox.scrollTop = 0;
    const list = document.getElementById('lx-scroll'); if (list) list.scrollTop = 0;
    window.scrollTo({ top: 0, behavior: 'auto' });
  }
  let sourceLoadPromise = null;
  // Navigation SSOT: view comes from index.html state.view (hash +
  // body[data-view] are its mirrors); everything online-search lives
  // here and tabs/platforms/placeholder are derived by paintNav().
  const nav = { type: 'song', source: 'kw', query: '', page: 1, hasMore: false, total: 0, allPage: 0, detail: null, returnTo: null };
  function paintNav() {
    for (const b of typeButtons) b.setAttribute('aria-pressed', String(b.dataset.type === nav.type));
    for (const b of platforms) b.setAttribute('aria-pressed', String(b.dataset.source === nav.source));
    query.placeholder = nav.type === 'singer' ? '搜索歌手名' : nav.type === 'album' ? '搜索专辑名' : nav.type === 'playlist' ? '搜索歌单' : '搜索歌名、歌手或专辑';
  }
  function navSnapshot() { return { type: nav.type, source: nav.source, query: nav.query, page: nav.page }; }
  let nowName = '';
  const typeButtons = [...document.querySelectorAll('.lx-types button')];
  const detailBox = $('lx-detail');
  let baseLoaded = false;
  const baseStorageKey = 'tinggelizi.lx.address';

  async function request(path, options = {}) {
    const headers = Object.assign({}, options.headers);
    if (options.password) headers['X-LX-Password'] = options.password;
    if (options.body) headers['Content-Type'] = 'application/json';
    const response = await fetch(`/api/mihome/${path}`, {
      method: options.method || 'GET',
      credentials: 'same-origin',
      cache: 'no-store',
      headers,
      body: options.body ? JSON.stringify(options.body) : undefined
    });
    const data = await response.json().catch(() => ({}));
    if (!response.ok) {
      const error = new Error(data.message || `请求失败（HTTP ${response.status}）`);
      error.status = response.status;
      error.needsRelogin = Boolean(data.needsRelogin);
      error.needsAdminPassword = Boolean(data.needsAdminPassword);
      if ((response.status === 401 || response.status === 409) && options.body?.target?.startsWith('speaker')) window.MiHome?.refreshState();
      throw error;
    }
    return data;
  }

  function explainSource(error) {
    explain(sourceAlert, error);
    if (error?.needsAdminPassword) adminPasswordInput?.focus();
  }
  function adminPassword() {
    const password = adminPasswordInput?.value || '';
    if (!password) {
      const error = new Error('请先填写管理员密码。');
      error.needsAdminPassword = true;
      throw error;
    }
    return password;
  }

  function explain(node, error) {
    node.textContent = error instanceof TypeError
      ? '无法连接服务。'
      : error.message;
  }

  function element(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function coverBox(item, round = false) {
    const box = element('span', 'lx-cover' + (round ? ' round' : ''));
    if (item.cover) {
      const image = new Image();
      image.src = item.cover; image.alt = ''; image.loading = 'lazy'; image.width = 44; image.height = 44;
      image.addEventListener('error', () => { box.textContent = (item.name || '♪').slice(0, 1); });
      box.append(image);
    } else box.textContent = (item.name || '♪').slice(0, 1);
    return box;
  }

  // Row click plays on the current output device: body[data-output]
  // mirrors state.output (the SSOT in index.html), same check the
  // 下一首 button already uses. Buttons keep their explicit target.
  function playOnCurrentOutput(song, preview, push) {
    if (document.body.dataset.output === 'speaker') pushSong(song, push);
    else previewSong(song, preview);
  }

  const mobileSongs = window.matchMedia('(max-width:680px)');
  const renderedSongLists = new Map();
  mobileSongs.addEventListener?.('change', () => {
    for (const [target, saved] of renderedSongLists) if (target.isConnected) renderSongs(saved.list, target, saved.offset);
  });

  function renderSongs(list, target = songs, offset = null) {
    renderedSongLists.set(target, { list, offset });
    window.tinggeliziMarquee?.cleanup(target);
    target.className = target === songs ? 'lx-songs' : 'pl-detail-songs';
    if (target === songs) currentSongs = list;
    if (target === songs) { playAll.hidden = list.length === 0; empty.hidden = list.length > 0; empty.textContent = '暂无结果'; }
    target.replaceChildren(...list.map((song, index) => {
      const item = element('li', 'lx-song');
      const order = element('span', 'lx-index', String((offset ?? (nav.page - 1) * 20) + index + 1).padStart(2, '0'));
      const text = element('div', 'lx-song-text');
      const titleLine = element('div', 'lx-title-line');
      const title = element('strong', 'lx-song-title song-marquee marquee-auto');
      title.title = `播放：${song.name}`;
      if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(title, song.name);
      else title.textContent = song.name;
      titleLine.append(title);
      if (song.quality) titleLine.append(element('span', 'lx-badge', song.quality));
      const detail = element('small', 'lx-song-detail');
      if (mobileSongs.matches) {
        detail.textContent = [song.singer, song.album].filter(Boolean).join(' · ') || '未知歌手';
      } else if (song.singer) {
        const singerLink = element('button', 'lx-singer-link song-marquee marquee-auto');
        if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(singerLink, song.singer); else singerLink.textContent = song.singer;
        singerLink.type = 'button';
        singerLink.title = `查看歌手：${song.singer}`;
        singerLink.addEventListener('click', () => openSingerSearch(song.singer));
        detail.append(singerLink);
        if (song.album) {
          const albumLink = element('button', 'lx-singer-link song-marquee marquee-auto');
          if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(albumLink, song.album); else albumLink.textContent = song.album;
          albumLink.type = 'button';
          albumLink.title = `查看专辑：${song.album}`;
          albumLink.addEventListener('click', () => openAlbumSearch(song.album));
          detail.append(document.createTextNode(' · '), albumLink);
        }
      } else detail.textContent = song.album || '未知歌手';
      text.append(titleLine, detail);
      const duration = element('span', 'lx-dur', song.interval || '—');

      const actions = element('div', 'lx-song-actions');
      const preview = element('button', 'lx-act', '试听');
      preview.type = 'button';
      preview.setAttribute('aria-label', `本机试听：${song.name}`);
      preview.addEventListener('click', () => previewSong(song, preview));
      const push = element('button', 'lx-act lx-act-primary', '小爱');
      push.type = 'button';
      push.title = '小爱';
      push.setAttribute('aria-label', `用音箱播放：${song.name}`);
      push.addEventListener('click', () => pushSong(song, push));
      const next = element('button', 'lx-act', '下一首');
      next.type = 'button';
      next.title = '下一首';
      next.setAttribute('aria-label', `下一首播放：${song.name}`);
      next.addEventListener('click', () => document.body.dataset.output === 'speaker' ? queueNextOnSpeaker(song, next) : queueSongs([song], next, true));
      const fav = element('button', 'lx-act lx-fav', chartFavorites.has(song.id) ? '♥' : '♡');
      fav.type = 'button'; fav.title = '收藏'; fav.setAttribute('aria-label', `收藏：${song.name}`);
      fav.dataset.searchId = song.id; fav.setAttribute('aria-pressed', String(chartFavorites.has(song.id)));
      fav.addEventListener('click', () => {
        const on = !chartFavorites.has(song.id);
        fav.textContent = on ? '♥' : '♡'; fav.setAttribute('aria-pressed', String(on));
        window.dispatchEvent(new CustomEvent('online-favorite', { detail: { favorite: on,
          track: { name: song.name, singer: song.singer, album: song.album || '', searchId: song.id, cover: song.cover || '' } } }));
      });
      actions.append(next, preview, push, fav);
      item.addEventListener('click', (event) => {
        if (event.target.closest('button') || (window.tinggeliziIsTap && !window.tinggeliziIsTap(event))) return;
        // Mobile: only title/cover play; singer/album/blank row areas are inert.
        if (mobileSongs.matches && !event.target.closest('.lx-song-title,.lx-cover')) return;
        playOnCurrentOutput(song, preview, push);
      });

      if (nowName && song.name === nowName) {
        item.classList.add('playing');
        item.append(order, coverBox(song), text, element('span', 'lx-eq', '▂▄▆'), duration, actions);
      } else item.append(order, coverBox(song), text, duration, actions);
      return item;
    }));
  }

  function paintPagination() {
    pagination.hidden = !nav.query;
    previousPage.disabled = nav.page <= 1;
    nextPage.disabled = !nav.hasMore;
    pageLabel.textContent = nav.allPage > 0 ? `第 ${nav.page} / ${nav.allPage} 页` : `第 ${nav.page} 页`;
  }

  function openEntitySearch(type, name, source) {
    if (document.body.dataset.view !== 'online') location.hash = 'online';
    nav.type = type;
    if (source && labels[source]) nav.source = source;
    nav.detail = null; nav.returnTo = null;
    query.value = name;
    paintNav();
    runSearch(1);
  }
  const openSingerSearch = (name, source) => openEntitySearch('singer', name, source);
  const openAlbumSearch = (name, source) => openEntitySearch('album', name, source);
  function goBackFromDetail() {
    const back = nav.returnTo;
    nav.detail = null; nav.returnTo = null; detailBox.hidden = true;
    if (back) {
      nav.type = back.type; nav.source = back.source; query.value = back.query;
      paintNav();
      runSearch(back.page || 1);
    } else runSearch(nav.page);
  }

  // In song search, a singer-name query also returns a singer entry card
  // above the songs, so 热门歌曲/播放全部 is one click away.
  function renderSingerEntry(items, term) {
    if (!Array.isArray(items) || !items.length) return;
    const needle = term.trim().toLowerCase();
    const item = items.find((entry) => entry.name?.toLowerCase() === needle)
      || items.find((entry) => entry.name?.toLowerCase().includes(needle) || needle.includes(entry.name?.toLowerCase() || '\0'));
    if (!item) return;
    const card = element('button', 'lx-singer-entry');
    card.type = 'button';
    card.setAttribute('aria-label', `打开歌手：${item.name}`);
    const meta = element('span', 'lx-singer-entry-meta');
    meta.append(element('strong', '', `歌手 · ${item.name}`),
      element('small', '', [item.detail, '查看热门歌曲'].filter(Boolean).join(' · ')));
    card.append(coverBox(item, true), meta, element('span', 'lx-singer-entry-go', '›'));
    card.addEventListener('click', () => openEntity(item, navSnapshot()));
    detailBox.replaceChildren(card);
    detailBox.hidden = false;
  }

  async function runSearch(page = 1, opts = {}) {
    const term = query.value.trim();
    nav.query = term;
    if (!term) {
      searchAlert.textContent = '请输入搜索词。';
      query.focus();
      return;
    }
    if (nav.type === 'singer' || nav.type === 'album' || nav.type === 'playlist') return runEntitySearch(term, page, opts);
    const token = ++searchSeq;
    searchButton.disabled = true;
    previousPage.disabled = true;
    nextPage.disabled = true;
    status.textContent = '搜索中…';
    searchAlert.textContent = '';
    try {
      nav.detail = null; detailBox.hidden = true;
      const [data, singerData] = await Promise.all([
        request(`songs?q=${encodeURIComponent(term)}&source=${encodeURIComponent(nav.source)}&limit=20&page=${page}`),
        page === 1
          ? request(`discover?type=singer&q=${encodeURIComponent(term)}&source=${encodeURIComponent(nav.source)}&page=1`).catch(() => null)
          : Promise.resolve(null)
      ]);
      if (token !== searchSeq) return;
      const list = Array.isArray(data.songs) ? data.songs : [];
      nav.query = term;
      nav.page = Math.max(1, Number(data.page) || page);
      nav.total = Number(data.total) || 0;
      nav.allPage = Number(data.allPage) || (nav.total > 0 ? Math.ceil(nav.total / 20) : 0);
      nav.hasMore = nav.allPage > 0 ? nav.page < nav.allPage : Boolean(data.hasMore) || list.length >= 20;
      renderSongs(list);
      renderSingerEntry(singerData?.items, term);
      try { localStorage.setItem(searchStorageKey, JSON.stringify({ term, source: nav.source, page: nav.page })); } catch { /* search still works without storage */ }
      paintPagination();
      if (opts.scrollTop) scrollOnlineTop();
      status.textContent = `第 ${nav.page} 页 · ${list.length} 首 · ${labels[nav.source] || nav.source}`;
      if ($('side-lx').textContent.includes('未连接')) setLXStatus(true, '洛雪已连接');
      if (!list.length && nav.page > 1) searchAlert.textContent = '没有更多结果。';
    } catch (error) {
      if (token !== searchSeq) return;
      status.textContent = '搜索失败';
      explain(searchAlert, error);
      paintPagination();
    } finally {
      if (token === searchSeq) {
        searchButton.disabled = false;
        paintPagination();
      }
    }
  }

async function queueNextOnSpeaker(song, button) {
    button.disabled = true;
    const deviceId = window.MiHome?.selected || '';
    // Optimistic: show in playlist instantly; server enqueues metadata
    // immediately and resolves the stream URL in the background.
    window.dispatchEvent(new CustomEvent('speaker-queue-optimistic', { detail: {
      selectedDevice: deviceId,
      name: song.name, artist: song.singer || '', album: song.album || '', cover: song.cover || '',
      seconds: song.durationMs ? song.durationMs / 1000 : 0
    } }));
    try {
      const data = await request('song', { method: 'POST', body: { id: song.id, target: 'speaker-next', deviceId } });
      window.dispatchEvent(new CustomEvent('speaker-queue', { detail: data }));
      searchAlert.textContent = '已加入待播：' + data.title;
      window.dispatchEvent(new CustomEvent('mihome-notice', { detail: searchAlert.textContent }));
    } catch (error) {
      window.dispatchEvent(new CustomEvent('speaker-queue-optimistic-clear', { detail: { selectedDevice: deviceId } }));
      explain(searchAlert, error);
    } finally {
      button.disabled = false;
    }
  }

  // Local queue resolution is on demand: enqueueing 332 songs must not
  // fire 332 resolve requests. index.html asks for a track when it
  // becomes current (play-all head, advance, manual jump); failures are
  // reported per track and the queue skips to the next song.
  const resolvingTracks = new Set();
  async function resolveQueuedTrack(queueId, searchId) {
    if (!queueId || !searchId || resolvingTracks.has(queueId)) return;
    resolvingTracks.add(queueId);
    try {
      const data = await request('song', { method: 'POST', body: { id: searchId } });
      window.dispatchEvent(new CustomEvent('online-track-resolved', { detail: {
        id: queueId, url: data.url, durationMs: data.durationMs, lyricId: data.lyricId || ''
      } }));
    } catch {
      window.dispatchEvent(new CustomEvent('online-track-failed', { detail: { id: queueId } }));
    } finally {
      resolvingTracks.delete(queueId);
    }
  }
  window.addEventListener('online-resolve-needed', (event) => {
    resolveQueuedTrack(event.detail?.queueId, event.detail?.searchId);
  });

  function queueSongs(list, button, next = false) {
    // Generic play-all/next follows current output SSOT; never switches
    // output. Explicit 试听/小爱 buttons keep their own targets.
    if (document.body.dataset.output === 'speaker') {
      if (next) { if (list[0]) queueNextOnSpeaker(list[0], button); }
      else pushAllSpeaker(list, button);
      return;
    }
    const tracks = list.filter(song => song.id).map(song => ({
      name: song.name, singer: song.singer, album: song.album || '', searchId: song.id, cover: song.cover || ''
    }));
    if (!tracks.length) {
      searchAlert.textContent = '结果已过期，请重新搜索。';
      return;
    }
    button.disabled = true;
    window.dispatchEvent(new CustomEvent('online-queue', { detail: { tracks, next } }));
    button.disabled = false;
    searchAlert.textContent = `已加入队列 ${tracks.length} 首。`;
  }

  async function previewSong(song, button) {
    button.disabled = true;
    try {
      const data = await request('song', { method: 'POST', body: { id: song.id } });
      window.dispatchEvent(new CustomEvent('online-preview', {
        detail: { url: data.url, name: song.name, singer: song.singer, durationMs: data.durationMs, lyricId: data.lyricId || '', album: data.album || '', cover: song.cover || '' }
      }));
      searchAlert.textContent = '';
    } catch (error) {
      explain(searchAlert, error);
    } finally {
      button.disabled = false;
    }
  }

  async function pushSong(song, button) {
    button.disabled = true;
    button.textContent = '推送中';
    const deviceId = window.MiHome?.selected || '';
    try {
      const data = await request('song', { method: 'POST', body: { id: song.id, target: 'speaker', deviceId } });
      window.dispatchEvent(new CustomEvent('mihome-track-pushed', { detail: data }));
      window.dispatchEvent(new CustomEvent('mihome-notice', { detail: `已推送到音箱：${data.title}` }));
    } catch (error) {
      explain(searchAlert, error);
    } finally {
      button.disabled = false;
      button.textContent = '小爱';
    }
  }

  function renderSources(list) {
    sourceCount.textContent = list.length ? `${list.length} 个` : '暂无音源';
    sourceList.replaceChildren(...list.map((entry) => {
      const item = element('li', 'lx-source');
      const failed = entry.status === 'failed';
      const dot = element('span', 'lx-dot');
      dot.dataset.state = failed ? 'error' : entry.enabled ? 'on' : 'off';
      const text = element('div', 'lx-source-text');
      const title = element('strong', '', [entry.name, entry.version ? `v${entry.version}` : ''].filter(Boolean).join(' '));
      const detail = element('small', '', [
        '公开源', entry.author,
        Array.isArray(entry.supported) && entry.supported.length ? `支持 ${entry.supported.join(' / ')}` : '',
        failed && entry.error ? entry.error : ''
      ].filter(Boolean).join(' · ') || (entry.enabled ? '已启用' : '未启用'));
      text.append(title, detail);

      const toggle = element('button', 'lx-switch');
      toggle.type = 'button';
      toggle.setAttribute('role', 'switch');
      toggle.setAttribute('aria-checked', String(Boolean(entry.enabled)));
      toggle.setAttribute('aria-label', `${entry.enabled ? '停用' : '启用'}音源：${entry.name}`);
      toggle.title = entry.enabled ? '停用' : '启用';
      toggle.addEventListener('click', () => toggleSource(entry, toggle));
      const actions = element('div', 'lx-source-actions');
      const remove = element('button', 'lx-act lx-source-delete', '删除');
      remove.type = 'button';
      remove.setAttribute('aria-label', `删除音源：${entry.name}`);
      remove.addEventListener('click', () => deleteSource(entry));
      actions.append(toggle, remove);
      item.append(dot, text, actions);
      return item;
    }));
  }

  function setBaseHint(text, state) {
    baseHint.textContent = text;
    if (state) baseHint.dataset.state = state;
    else delete baseHint.dataset.state;
  }

  function resetResults(message) {
    searchSeq++;
    nav.detail = null; detailBox.hidden = true;
    songs.className = 'lx-songs';
    songs.replaceChildren();
    empty.hidden = false;
    empty.textContent = message;
    status.textContent = '';
    nav.query = '';
    currentSongs = [];
    playAll.hidden = true;
    pagination.hidden = true;
  }

  async function applyBase() {
    const raw = baseInput.value.trim();
    let parsed = null;
    try {
      parsed = new URL(raw);
    } catch {
      parsed = null;
    }
    if (restoredBase && raw === restoredBase) {
      try { localStorage.setItem(baseStorageKey, raw); } catch { /* no-op */ }
      setBaseHint(`已连接 ${raw}`, 'ok');
      return;
    }
    if (!raw || !parsed || (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') || parsed.username || parsed.password) {
      setBaseHint('地址无效。', 'error');
      baseInput.focus();
      return;
    }
    baseSave.disabled = true;
    baseSave.textContent = '连接中';
    try {
      const data = await request('lx', { method: 'POST', body: { address: raw } });
      const address = data.address || raw;
      baseInput.value = address;
      try {
        localStorage.setItem(baseStorageKey, address);
      } catch {
        /* storage can be unavailable; the address still applies this session */
      }
      setBaseHint(`已连接 ${address}`, 'ok');
      resetResults('暂无结果');
      await loadSources();
    } catch (error) {
      setBaseHint(error instanceof TypeError ? '无法连接服务。' : error.message, 'error');
    } finally {
      baseSave.disabled = false;
      baseSave.textContent = '应用';
    }
  }

  async function loadBase() {
    if (baseLoaded) return;
    baseLoaded = true;
    let saved = '';
    try {
      saved = localStorage.getItem(baseStorageKey) || '';
    } catch {
      saved = '';
    }
    let address = '';
    let serverSaved = false;
    try {
      const data = await request('lx');
      address = data.address || '';
      serverSaved = Boolean(data.saved);
    } catch (error) {
      setBaseHint(error.message, 'error');
    }
    // Server address is authoritative (saved file on the Go side);
    // localStorage is only a cache. The one exception is migration:
    // server still on the -lx default (nothing saved) while this
    // browser holds an address from an older version.
    if (saved && saved !== address && !serverSaved) {
      baseInput.value = saved;
      restoredBase = saved;
      await applyBase();
      return;
    }
    if (address) {
      try { localStorage.setItem(baseStorageKey, address); } catch { /* cache only */ }
    }
    restoredBase = address;
    baseInput.value = address;
    if (address) setBaseHint(`当前：${address}`);
    await loadSources();
  }

  function setLXStatus(connected, label) {
    $('side-lx-dot').className = 'dot' + (connected ? ' on' : '');
    $('side-lx').textContent = label;
  }
  function loadSources(force = false) {
    if (sourceDeletePending && !force) return sourceLoadPromise || Promise.resolve();
    if (sourceLoadPromise) return sourceLoadPromise;
    refreshButton.disabled = true;
    sourceLoadPromise = (async () => {
      try {
        const data = await request('sources', { password: adminPasswordInput?.value || '' });
        const list = Array.isArray(data.sources) ? data.sources : [];
        renderSources(list);
        const enabled = list.filter((entry) => entry.enabled).length;
        setLXStatus(true, enabled ? `洛雪音源 ${enabled} 个启用` : '洛雪已连接 · 音源未启用');
        sourceAlert.textContent = '';
      } catch (error) {
        sourceList.replaceChildren();
        explainSource(error);
        // Probe actual connectivity before claiming "未连接".
        let connected = false;
        try { connected = Boolean((await request('lx-status')).connected); } catch { connected = false; }
        if (connected) {
          sourceCount.textContent = '已连接';
          setLXStatus(true, '洛雪已连接');
        } else {
          sourceCount.textContent = '未连接';
          setLXStatus(false, '洛雪音源未连接');
        }
      } finally {
        sourceLoadPromise = null;
        refreshButton.disabled = false;
      }
    })();
    return sourceLoadPromise;
  }

  async function toggleSource(entry, button) {
    if (sourceDeletePending) return;
    button.disabled = true;
    try {
      await request('source/toggle', {
        method: 'POST', password: adminPassword(),
        body: { id: entry.id, enabled: !entry.enabled, allowUnsafe: Boolean(entry.requireUnsafe) }
      });
      sourceAlert.textContent = entry.enabled ? `已停用：${entry.name}` : `已启用：${entry.name}`;
      await loadSources();
    } catch (error) {
      explainSource(error);
    } finally {
      button.disabled = false;
    }
  }

  function confirmSourceDelete(entry) {
    return new Promise((resolve) => {
      const dialog = element('dialog', 'lx-source-confirm');
      dialog.setAttribute('role', 'alertdialog');
      dialog.setAttribute('aria-labelledby', 'lx-source-delete-title');
      dialog.setAttribute('aria-describedby', 'lx-source-delete-description');
      const title = element('h2', '', '删除音源');
      title.id = 'lx-source-delete-title';
      const message = element('p', '', `确定删除公开音源“${entry.name}”？这会影响所有用户，删除后需要重新导入才能恢复。`);
      message.id = 'lx-source-delete-description';
      const actions = element('div', 'mi-modal-actions');
      const cancel = element('button', 'mi-quiet-button', '取消');
      cancel.type = 'button';
      const confirm = element('button', 'mi-primary', '确认删除');
      confirm.type = 'button';
      cancel.addEventListener('click', () => dialog.close());
      confirm.addEventListener('click', () => dialog.close('delete'));
      dialog.addEventListener('keydown', (event) => {
        if (event.key === 'Escape') event.stopPropagation();
      });
      dialog.addEventListener('close', () => {
        const confirmed = dialog.returnValue === 'delete';
        dialog.remove();
        resolve(confirmed);
      });
      actions.append(cancel, confirm);
      dialog.append(title, message, actions);
      document.body.append(dialog);
      dialog.showModal();
      cancel.focus();
    });
  }

  let sourceDeletePending = false;
  async function deleteSource(entry) {
    if (sourceDeletePending) return;
    if (importBusy) {
      sourceAlert.textContent = '请等待当前导入完成。';
      return;
    }
    sourceDeletePending = true;
    try {
      adminPassword();
      if (!await confirmSourceDelete(entry)) return;
      if (sourceLoadPromise) await sourceLoadPromise;
      refreshButton.disabled = true;
      for (const action of sourceList.querySelectorAll('.lx-source-delete')) action.disabled = true;
      for (const action of sourceList.querySelectorAll('.lx-switch')) action.disabled = true;
      for (const control of [importURL, importButton, uploadScript, uploadButton, fileInput, fileButton]) control.disabled = true;
      await request('source/delete', {
        method: 'POST', password: adminPassword(),
        body: { id: entry.id }
      });
      await loadSources(true);
      sourceAlert.textContent = sourceAlert.textContent
        ? `已删除：${entry.name}；列表刷新失败：${sourceAlert.textContent}`
        : `已删除：${entry.name}`;
    } catch (error) {
      explainSource(error);
    } finally {
      for (const action of sourceList.querySelectorAll('.lx-source-delete')) action.disabled = false;
      for (const action of sourceList.querySelectorAll('.lx-switch')) action.disabled = false;
      for (const control of [importURL, importButton, uploadScript, uploadButton, fileInput, fileButton]) control.disabled = false;
      refreshButton.disabled = false;
      sourceDeletePending = false;
    }
  }

  async function importFromURL() {
    if (sourceDeletePending) return;
    const url = importURL.value.trim();
    if (!url) {
      sourceAlert.textContent = '先填入音源脚本地址。';
      importURL.focus();
      return;
    }
    if (importBusy) return;
    setImportBusy(true);
    importButton.textContent = '导入中';
    try {
      const data = await request('source/import', {
        method: 'POST', password: adminPassword(), body: { url }
      });
      importURL.value = '';
      sourceAlert.textContent = `已导入并启用 ${data.filename || data.id || '音源'}。`;
      await loadSources();
    } catch (error) {
      explainSource(error);
    } finally {
      setImportBusy(false);
      importButton.textContent = '导入';
    }
  }

  let importBusy = false;
  function setImportBusy(busy) {
    importBusy = busy;
    importButton.disabled = busy;
    uploadButton.disabled = busy;
    fileButton.disabled = busy;
    fileInput.disabled = busy;
  }
  async function importScript(script, filename, button, busyText, idleText, onDone) {
    if (sourceDeletePending) return false;
    if (importBusy) return false;
    setImportBusy(true);
    button.textContent = busyText;
    try {
      const body = filename ? { script, filename } : { script };
      const data = await request('source/import', {
        method: 'POST', password: adminPassword(), body
      });
      if (onDone) onDone();
      sourceAlert.textContent = `已导入并启用 ${data.filename || data.id || filename || '音源'}。`;
      await loadSources();
      return true;
    } catch (error) {
      explainSource(error);
      return false;
    } finally {
      setImportBusy(false);
      button.textContent = idleText;
    }
  }

  async function uploadScriptFile() {
    const script = uploadScript.value;
    if (!script.trim()) {
      sourceAlert.textContent = '先粘贴音源脚本内容。';
      uploadScript.focus();
      return;
    }
    await importScript(script, '', uploadButton, '识别中', '识别并导入', () => { uploadScript.value = ''; });
  }

  async function importSourceFile(file) {
    const name = String(file?.name || '').split(/[\\/]/).pop() || '';
    fileName.textContent = name || '未选择文件 · 最大 512 KB';
    if (!file) return;
    if (!/\.js$/i.test(name)) {
      sourceAlert.textContent = '只支持 .js 音源脚本文件。';
      return;
    }
    if (!file.size) {
      sourceAlert.textContent = '文件是空的。';
      return;
    }
    if (file.size > 512 * 1024) {
      sourceAlert.textContent = '脚本超过 512 KB。';
      return;
    }
    let script;
    try {
      script = typeof file.text === 'function' ? await file.text() : await new Promise((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => resolve(String(reader.result || ''));
        reader.onerror = () => reject(reader.error || new Error('读取失败'));
        reader.readAsText(file);
      });
    } catch {
      sourceAlert.textContent = '文件读取失败，请重新选择。';
      return;
    }
    if (!script.trim() || script.includes('\0')) {
      sourceAlert.textContent = '文件内容不是有效的音源脚本。';
      return;
    }
    await importScript(script, name.slice(0, 128), fileButton, '导入中', '上传 .js 文件');
  }

  for (const button of platforms) {
    button.addEventListener('click', () => {
      nav.source = button.dataset.source;
      paintNav();
      if (query.value.trim()) runSearch(1);
    });
  }
  playAll.addEventListener('click', () => queueSongs(currentSongs.slice(), playAll));
  searchButton.addEventListener('click', () => runSearch(1));
  previousPage.addEventListener('click', () => { if (nav.page > 1) runSearch(nav.page - 1, { scrollTop: true }); });
  nextPage.addEventListener('click', () => { if (nav.hasMore) runSearch(nav.page + 1, { scrollTop: true }); });
  refreshButton.addEventListener('click', loadSources);
  baseSave.addEventListener('click', applyBase);
  importButton.addEventListener('click', importFromURL);
  uploadButton.addEventListener('click', uploadScriptFile);
  fileButton.addEventListener('click', () => fileInput.click());
  fileInput.addEventListener('change', async () => {
    const file = fileInput.files?.[0];
    fileInput.value = '';
    await importSourceFile(file);
  });
  query.addEventListener('keydown', (event) => { if (event.key === 'Enter') runSearch(1); });
  baseInput.addEventListener('keydown', (event) => {
    if (event.key === 'Enter') {
      event.preventDefault();
      applyBase();
    }
  });
  function renderEntities(items, kind) {
    currentSongs = [];
    playAll.hidden = true;
    empty.hidden = items.length > 0;
    empty.textContent = '暂无结果';
    songs.className = 'lx-entities';
    songs.replaceChildren(...items.map((item) => {
      const cell = element('li');
      const button = element('button', 'lx-entity');
      button.type = 'button';
      button.setAttribute('aria-label', `打开${kind === 'singer' ? '歌手' : kind === 'album' ? '专辑' : kind === 'playlist' ? '歌单' : '榜单'}：${item.name}`);
      const title = element('strong', 'song-marquee marquee-auto');
      if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(title, item.name); else title.textContent = item.name;
      const coverWrap = element('span', 'pl-cover-wrap');
      coverWrap.append(coverBox(item, kind === 'singer'));
      if (item.playCount) coverWrap.append(element('span', 'pl-plays', `▶ ${item.playCount}`));
      button.append(coverWrap, title,
        element('small', '', [item.singer, item.count ? `${item.count} 首` : '', kind === 'playlist' ? '' : item.detail].filter(Boolean).join(' · ') || labels[item.source || nav.source] || ''));
      button.addEventListener('click', () => openEntity(item, navSnapshot()));
      cell.append(button);
      return cell;
    }));
  }

  async function runEntitySearch(term, page, opts = {}) {
    const token = ++searchSeq;
    searchButton.disabled = true;
    status.textContent = '搜索中…';
    searchAlert.textContent = '';
    try {
      const data = await request(`discover?type=${nav.type}&q=${encodeURIComponent(term)}&source=${encodeURIComponent(nav.source)}&page=${page}`);
      if (token !== searchSeq) return;
      nav.detail = null; detailBox.hidden = true;
      nav.query = term;
      nav.page = Math.max(1, Number(data.page) || page);
      nav.total = Number(data.total) || 0;
      nav.allPage = nav.total > 0 ? Math.ceil(nav.total / 20) : 0;
      const items = Array.isArray(data.items) ? data.items : [];
      nav.hasMore = nav.allPage > 0 ? nav.page < nav.allPage : Boolean(data.hasMore) || items.length >= 20;
      renderEntities(items, nav.type);
      paintPagination();
      if (opts.scrollTop) scrollOnlineTop();
      status.textContent = `第 ${nav.page} 页 · ${items.length} 个${nav.type === 'singer' ? '歌手' : nav.type === 'album' ? '专辑' : '歌单'} · ${labels[nav.source] || nav.source}`;
    } catch (error) {
      if (token !== searchSeq) return;
      status.textContent = '搜索失败';
      explain(searchAlert, error);
      empty.hidden = false;
      empty.textContent = '搜索不可用';
      songs.replaceChildren();
    } finally {
      if (token === searchSeq) { searchButton.disabled = false; paintPagination(); }
    }
  }

  async function pushAllSpeaker(list, button) {
    const playable = list.filter((song) => song.id);
    if (!playable.length) { searchAlert.textContent = '结果已过期。'; return; }
    button.disabled = true;
    const deviceId = window.MiHome?.selected || '';
    // Whole list in one request: the server enqueues everything FIFO
    // before resolving the first song. Optimistic entries make the
    // playlist badge show the full count immediately.
    window.dispatchEvent(new CustomEvent('speaker-queue-optimistic-all', { detail: {
      selectedDevice: deviceId,
      tracks: playable.map((song) => ({
        name: song.name, artist: song.singer || '', album: song.album || '', cover: song.cover || '',
        seconds: song.durationMs ? song.durationMs / 1000 : 0
      }))
    } }));
    try {
      const data = await request('song', { method: 'POST', body: { ids: playable.map((song) => song.id), target: 'speaker-all', deviceId } });
      window.dispatchEvent(new CustomEvent('mihome-track-pushed', { detail: data }));
      const total = Array.isArray(data.queue) ? data.queue.length : playable.length;
      searchAlert.textContent = data.ok
        ? `已推送到小爱：${data.title}，共 ${total} 首${data.failed ? `，${data.failed} 首失败已跳过` : ''}。`
        : (data.message || `已加入 ${total} 首。`);
    } catch (error) {
      window.dispatchEvent(new CustomEvent('speaker-queue-optimistic-clear', { detail: { selectedDevice: deviceId } }));
      explain(searchAlert, error);
    } finally {
      button.disabled = false;
    }
  }

  async function fetchEntitySongs(item, token) {
    const path = item.kind === 'singer' ? 'artist' : item.kind === 'album' ? 'album' : item.kind === 'playlist' ? 'playlist' : 'chart';
    if (item.kind !== 'playlist') {
      const data = await request(`${path}?id=${encodeURIComponent(item.id)}`);
      return { entity: data.artist || data.album || data.chart || item, list: Array.isArray(data.songs) ? data.songs : [] };
    }
    // Playlist detail page size varies by platform; gather pages
    // (dedupe guards platforms ignoring page), paginate locally.
    const seen = new Set(); const all = []; let entity = item;
    for (let page = 1; page <= 10; page++) {
      let data;
      try {
        data = await request(`playlist?id=${encodeURIComponent(item.id)}&page=${page}`);
      } catch (error) {
        if (page > 1 && all.length) break; // keep gathered songs
        throw error;
      }
      if (token !== undefined && token !== searchSeq && token !== plSeq) return null;
      entity = data.playlist || entity;
      const list = Array.isArray(data.songs) ? data.songs : [];
      let added = 0;
      for (const song of list) if (song.id && !seen.has(song.id)) { seen.add(song.id); all.push(song); added++; }
      if (!data.hasMore || !added) break;
    }
    return { entity, list: all };
  }

  function renderDetailState(box, message, backLabel, onBack, onRetry) {
    const back = element('button', 'lx-back', backLabel);
    back.type = 'button';
    back.addEventListener('click', onBack);
    const nodes = [back, element('p', 'lx-empty', message)];
    if (onRetry) {
      const retry = element('button', 'lx-act', '重试');
      retry.type = 'button';
      retry.addEventListener('click', onRetry);
      nodes.push(retry);
    }
    box.replaceChildren(...nodes);
    box.hidden = false;
  }

  function renderDetailInto(box, item, entity, list, backLabel, onBack) {
    const back = element('button', 'lx-back', backLabel);
    back.type = 'button';
    back.addEventListener('click', onBack);
    const head = element('div', 'lx-detail-head');
    const meta = element('div', 'lx-detail-meta');
    const title = element('h3', 'song-marquee marquee-auto');
    if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(title, entity.name); else title.textContent = entity.name;
    meta.append(title);
    const detailText = (entity.detail || '').split(' · ').filter((part) => !/^\d+ 首歌$/.test(part)).join(' · ');
    const sub = [entity.singer, `${list.length} 首`, entity.playCount ? `▶ ${entity.playCount}` : '', detailText]
      .filter(Boolean).join(' · ');
    meta.append(element('p', '', sub));
    const actions = element('div', 'lx-detail-actions');
    const playLocal = element('button', 'lx-act lx-act-primary', '▶ 播放全部');
    playLocal.type = 'button';
    playLocal.addEventListener('click', () => queueSongs(list.slice(), playLocal));
    const playSpeaker = element('button', 'lx-act', '推送小爱播放全部');
    playSpeaker.type = 'button';
    playSpeaker.addEventListener('click', () => pushAllSpeaker(list, playSpeaker));
    playLocal.disabled = !list.length;
    playSpeaker.disabled = !list.length;
    actions.append(playLocal, playSpeaker);
    meta.append(actions);
    head.append(coverBox(entity, item.kind === 'singer'), meta);
    const songsBox = element('ul', 'pl-detail-songs');
    const pager = element('nav', 'lx-pagination pl-pagination');
    pager.setAttribute('aria-label', '详情分页');
    const prev = element('button', 'lx-act', '上一页'); prev.type = 'button';
    const label = element('span', '');
    const next = element('button', 'lx-act', '下一页'); next.type = 'button';
    pager.append(prev, label, next);
    let page = 1;
    const pageSize = 20;
    const paint = () => {
      const pages = Math.max(1, Math.ceil(list.length / pageSize));
      page = Math.min(Math.max(1, page), pages);
      renderSongs(list.slice((page - 1) * pageSize, page * pageSize), songsBox, (page - 1) * pageSize);
      pager.hidden = list.length <= pageSize;
      label.textContent = `第 ${page} / ${pages} 页`;
      prev.disabled = page <= 1; next.disabled = page >= pages;
    };
    const scroll = element('div', 'lx-detail-scroll');
    scroll.append(back, head, songsBox);
    prev.addEventListener('click', () => { page--; paint(); scroll.scrollTop = 0; });
    next.addEventListener('click', () => { page++; paint(); scroll.scrollTop = 0; });
    box.replaceChildren(scroll, pager);
    box.hidden = false;
    paint();
    if (!list.length) songsBox.replaceChildren(element('li', 'lx-empty', '暂无歌曲'));
  }

  async function openEntity(item, returnTo) {
    const token = ++searchSeq;
    status.textContent = '加载中…';
    searchAlert.textContent = '';
    nav.detail = { kind: item.kind, entity: item };
    nav.returnTo = returnTo || nav.returnTo || null;
    const backLabel = item.kind === 'chart' ? '← 返回排行榜' : nav.returnTo?.type === 'song' ? '← 返回歌曲搜索' : '← 返回搜索结果';
    pagination.hidden = true;
    playAll.hidden = true;
    renderDetailState(detailBox, `正在加载「${item.name || ''}」…`, backLabel, goBackFromDetail);
    try {
      const result = await fetchEntitySongs(item, token);
      if (!result || token !== searchSeq) return;
      const { entity, list } = result;
      nav.detail = { kind: item.kind, entity };
      if (item.kind === 'singer' || item.kind === 'album' || item.kind === 'playlist') {
        nav.type = item.kind;
        if (item.source && labels[item.source]) nav.source = item.source;
        query.value = entity.name || item.name || query.value;
        paintNav();
      }
      renderDetailInto(detailBox, item, entity, list, backLabel, goBackFromDetail);
      songs.replaceChildren();
      empty.hidden = true;
      nav.page = 1;
      nav.query = '';
      pagination.hidden = true;
      playAll.hidden = true;
      status.textContent = `${entity.name} · ${list.length} 首 · ${labels[entity.source || nav.source] || ''}`;
    } catch (error) {
      if (token !== searchSeq) return;
      status.textContent = '加载失败';
      explain(searchAlert, error);
      renderDetailState(detailBox, '加载失败，请重试或返回。', backLabel, goBackFromDetail,
        () => openEntity(item, nav.returnTo));
    }
  }

  // ===== 排行榜：LX 布局（平台下拉 + 左榜单 + 右歌曲表分页） =====
  const chartEls = {
    source: $('chart-source'), sourceLabel: $('chart-source-label'), menu: $('chart-source-menu'),
    name: $('chart-name'), count: $('chart-count'), boards: $('chart-boards'),
    songs: $('chart-songs'), empty: $('chart-empty'), alert: $('chart-alert'),
    playAll: $('chart-play-all'), pushAll: $('chart-push-all'),
    pagination: $('chart-pagination'), pageLabel: $('chart-page-label'),
    first: $('chart-first'), prev: $('chart-prev'), next: $('chart-next'), last: $('chart-last')
  };
  let chartBoardsPointer = null;
  let chartBoardsSuppressClick = false;
  chartEls.boards.addEventListener('pointerdown', (event) => {
    if (!event.isPrimary || (event.pointerType === 'mouse' && event.button !== 0)
      || chartEls.boards.scrollWidth <= chartEls.boards.clientWidth) return;
    chartBoardsSuppressClick = false;
    chartBoardsPointer = { id: event.pointerId, x: event.clientX, y: event.clientY,
      scrollLeft: chartEls.boards.scrollLeft, dragging: false };
  });
  chartEls.boards.addEventListener('pointermove', (event) => {
    const gesture = chartBoardsPointer;
    if (!gesture || event.pointerId !== gesture.id) return;
    const dx = event.clientX - gesture.x;
    const dy = event.clientY - gesture.y;
    if (!gesture.dragging) {
      if (Math.max(Math.abs(dx), Math.abs(dy)) < 7) return;
      if (Math.abs(dx) <= Math.abs(dy)) { chartBoardsPointer = null; return; }
      gesture.dragging = true;
      chartEls.boards.classList.add('is-dragging');
      try { chartEls.boards.setPointerCapture(event.pointerId); } catch { /* pointer may have ended */ }
    }
    chartEls.boards.scrollLeft = gesture.scrollLeft - dx;
    event.preventDefault();
  });
  const endChartBoardsPointer = (event, cancelled = false) => {
    const gesture = chartBoardsPointer;
    if (!gesture || (event && event.pointerId !== gesture.id)) return;
    chartBoardsPointer = null;
    chartEls.boards.classList.remove('is-dragging');
    chartBoardsSuppressClick = Boolean(gesture.dragging && !cancelled);
  };
  chartEls.boards.addEventListener('pointerup', (event) => endChartBoardsPointer(event));
  chartEls.boards.addEventListener('pointercancel', (event) => endChartBoardsPointer(event, true));
  chartEls.boards.addEventListener('click', (event) => {
    if (!chartBoardsSuppressClick || event.detail === 0) return;
    chartBoardsSuppressClick = false;
    if (!event.target.closest?.('.chart-board')) return;
    event.preventDefault();
    event.stopImmediatePropagation();
  }, true);
  const chartPlatforms = [['wy', '网易云'], ['tx', 'QQ'], ['kg', '酷狗'], ['kw', '酷我'], ['mg', '咪咕']];
  const chartSrcBadge = { wy: '网易', tx: 'QQ', kg: '酷狗', kw: '酷我', mg: '咪咕' };
  const chartPageSize = 20;
  let chartSource = 'wy';
  let chartBoards = [];
  let chartBoard = null;
  let chartSongs = [];
  let chartPage = 1;
  let chartSeq = 0;
  let chartLoaded = false;
  // Derived view of the favorites SSOT in index.html; never toggled
  // independently of it (the click below only sends the intent).
  let chartFavorites = new Set();
  window.addEventListener('favorites-changed', (event) => {
    chartFavorites = new Set(event.detail?.searchIds || []);
    document.querySelectorAll('.lx-fav,.chart-fav').forEach((button) => {
      const on = chartFavorites.has(button.dataset.searchId);
      button.textContent = on ? '♥' : '♡';
      button.setAttribute('aria-pressed', String(on));
    });
  });
  window.dispatchEvent(new Event('favorites-request'));

  // Shared action helpers report through searchAlert; mirror into the chart page.
  new MutationObserver(() => { chartEls.alert.textContent = searchAlert.textContent; })
    .observe(searchAlert, { childList: true, characterData: true, subtree: true });

  function chartSetSource(source) {
    chartSource = source;
    chartEls.sourceLabel.textContent = (chartPlatforms.find(([id]) => id === source) || [])[1] || source;
    for (const button of chartEls.menu.children) {
      const selected = button.dataset.source === source;
      button.setAttribute('aria-selected', String(selected));
      button.querySelector('.chart-check').textContent = selected ? '✓' : '';
    }
  }
  function chartCloseMenu() {
    chartEls.menu.hidden = true;
    chartEls.source.setAttribute('aria-expanded', 'false');
  }
  for (const [id, label] of chartPlatforms) {
    const button = element('button', '', label);
    button.type = 'button';
    button.dataset.source = id;
    button.setAttribute('role', 'option');
    button.append(element('span', 'chart-check', ''));
    button.addEventListener('click', () => {
      chartCloseMenu();
      if (id !== chartSource) { chartSetSource(id); loadChartBoards(); }
    });
    chartEls.menu.append(button);
  }
  chartSetSource(chartSource);
  chartEls.source.addEventListener('click', () => {
    const open = chartEls.menu.hidden;
    chartEls.menu.hidden = !open;
    chartEls.source.setAttribute('aria-expanded', String(open));
  });
  document.addEventListener('click', (event) => {
    if (!chartEls.menu.hidden && !event.target.closest('.chart-source-wrap')) chartCloseMenu();
  });
  document.addEventListener('keydown', (event) => { if (event.key === 'Escape') chartCloseMenu(); });

  async function loadChartBoards() {
    const token = ++chartSeq;
    chartBoard = null; chartSongs = []; chartPage = 1;
    chartEls.name.textContent = '排行榜';
    chartEls.count.textContent = '';
    chartEls.playAll.hidden = true; chartEls.pushAll.hidden = true;
    chartEls.pagination.hidden = true;
    chartEls.songs.replaceChildren();
    chartEls.empty.hidden = false;
    chartEls.empty.textContent = '正在加载排行榜…';
    chartEls.boards.replaceChildren();
    try {
      const data = await request(`charts?source=${encodeURIComponent(chartSource)}`);
      if (token !== chartSeq) return;
      chartBoards = Array.isArray(data.items) ? data.items : [];
      chartLoaded = true;
      renderChartBoards();
      if (chartBoards.length) selectChartBoard(chartBoards[0]);
      else chartEls.empty.textContent = '暂无排行榜';
    } catch (error) {
      if (token !== chartSeq) return;
      chartEls.empty.textContent = '排行榜不可用';
      explain(chartEls.alert, error);
    }
  }

  function renderChartBoards() {
    chartEls.boards.replaceChildren(...chartBoards.map((board, index) => {
      const li = element('li');
      const button = element('button', 'chart-board');
      button.type = 'button';
      button.dataset.id = board.id;
      button.setAttribute('aria-current', String(chartBoard?.id === board.id));
      button.append(element('span', 'chart-board-num', String(index + 1)),
        element('span', 'chart-board-name', board.name));
      button.addEventListener('click', () => selectChartBoard(board));
      li.append(button);
      return li;
    }));
  }

  async function selectChartBoard(board) {
    const token = ++chartSeq;
    chartBoard = board;
    chartPage = 1;
    chartSongs = [];
    renderChartBoards();
    chartEls.name.textContent = board.name;
    chartEls.count.textContent = '';
    chartEls.playAll.hidden = true; chartEls.pushAll.hidden = true;
    chartEls.pagination.hidden = true;
    chartEls.songs.replaceChildren();
    chartEls.empty.hidden = false;
    chartEls.empty.textContent = `正在加载「${board.name}」…`;
    try {
      // lxserver returns up to 100 songs per page; gather the whole board
      // (dedupe guards platforms that ignore the page parameter), then
      // paginate 20 per page like LX Music.
      const seen = new Set();
      const all = [];
      for (let page = 1; page <= 5; page++) {
        const data = await request(`chart?id=${encodeURIComponent(board.id)}&page=${page}`);
        if (token !== chartSeq) return;
        const list = Array.isArray(data.songs) ? data.songs : [];
        let added = 0;
        for (const song of list) {
          if (song.id && !seen.has(song.id)) { seen.add(song.id); all.push(song); added++; }
        }
        if (!data.hasMore || !added) break;
      }
      if (token !== chartSeq) return;
      chartSongs = all;
      chartEls.count.textContent = `· ${all.length} 首`;
      chartEls.playAll.hidden = !all.length;
      chartEls.pushAll.hidden = !all.length;
      renderChartPage();
    } catch (error) {
      if (token !== chartSeq) return;
      chartEls.empty.hidden = false;
      chartEls.empty.textContent = '加载失败';
      explain(chartEls.alert, error);
    }
  }

  function chartAction(label, title, handler, primary = false, cls = '') {
    const button = element('button', 'lx-act' + (primary ? ' lx-act-primary' : '') + (cls ? ' ' + cls : ''), label);
    button.type = 'button';
    button.title = title;
    button.addEventListener('click', () => handler(button));
    return button;
  }

  function renderChartPage() {
    const pages = Math.max(1, Math.ceil(chartSongs.length / chartPageSize));
    chartPage = Math.min(Math.max(1, chartPage), pages);
    const start = (chartPage - 1) * chartPageSize;
    const rows = chartSongs.slice(start, start + chartPageSize);
    chartEls.empty.hidden = rows.length > 0;
    if (!rows.length) chartEls.empty.textContent = '暂无歌曲';
    window.tinggeliziMarquee?.cleanup(chartEls.songs);
    chartEls.songs.replaceChildren(...rows.map((song, offset) => {
      const rank = start + offset + 1;
      const tr = element('tr', nowName && song.name === nowName ? 'playing' : '');
      const rankCell = element('td', 'chart-rank' + (rank <= 3 ? ' top' : ''), String(rank));
      const songCell = element('td');
      const wrap = element('div', 'chart-song-cell');
      const text = element('div', 'chart-song-text');
      const chartTitle = element('strong', 'song-marquee marquee-auto');
      if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(chartTitle, song.name);
      else chartTitle.textContent = song.name;
      text.append(chartTitle);
      const badges = element('span', 'chart-badges');
      badges.append(element('span', 'chart-badge chart-badge-src', chartSrcBadge[chartSource] || labels[chartSource] || ''));
      if (song.quality) badges.append(element('span', 'chart-badge chart-badge-q', song.quality));
      text.append(badges);
      wrap.append(coverBox(song), text);
      songCell.append(wrap);
      const chartLink = (text, title, handler) => {
        const link = element('button', 'lx-singer-link chart-cell-text song-marquee marquee-auto');
        link.type = 'button';
        if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(link, text);
        else link.textContent = text;
        link.title = title;
        link.setAttribute('aria-label', title);
        link.addEventListener('click', handler);
        return link;
      };
      const singerCell = element('td', 'chart-col-singer');
      if (song.singer) singerCell.append(chartLink(song.singer, `查看歌手：${song.singer}`, () => openSingerSearch(song.singer, chartSource)));
      else singerCell.append(element('span', 'chart-cell-text', '—'));
      const albumCell = element('td', 'chart-col-album');
      if (song.album) albumCell.append(chartLink(song.album, `查看专辑：${song.album}`, () => openAlbumSearch(song.album, chartSource)));
      else albumCell.append(element('span', 'chart-cell-text', '—'));
      const timeCell = element('td', 'chart-col-time');
      timeCell.append(element('span', 'chart-cell-text', song.interval || '—'));
      const opsCell = element('td', 'chart-col-ops');
      const ops = element('div', 'chart-ops');
      const fav = element('button', 'chart-fav', chartFavorites.has(song.id) ? '♥' : '♡');
      fav.type = 'button';
      fav.title = '收藏';
      fav.setAttribute('aria-label', `收藏：${song.name}`);
      fav.dataset.searchId = song.id; fav.setAttribute('aria-pressed', String(chartFavorites.has(song.id)));
      fav.addEventListener('click', () => {
        const on = !chartFavorites.has(song.id);
        fav.textContent = on ? '♥' : '♡';
        fav.setAttribute('aria-pressed', String(on));
        window.dispatchEvent(new CustomEvent('online-favorite', { detail: {
          favorite: on,
          track: { name: song.name, singer: song.singer, album: song.album || '', searchId: song.id, cover: song.cover || '' }
        } }));
      });
      const chartPreview = chartAction('试听', `本机试听：${song.name}`, (b) => previewSong(song, b));
      const chartPush = chartAction('小爱', '小爱', (b) => pushSong(song, b), true);
      ops.append(
        chartPreview,
        chartPush,
        chartAction('下一首', '下一首', (b) =>
          document.body.dataset.output === 'speaker' ? queueNextOnSpeaker(song, b) : queueSongs([song], b, true), false, 'chart-op-next'),
        fav
      );
      opsCell.append(ops);
      tr.title = `播放：${song.name}`;
      tr.addEventListener('click', (event) => {
        if (event.target.closest('button') || (window.tinggeliziIsTap && !window.tinggeliziIsTap(event))) return;
        playOnCurrentOutput(song, chartPreview, chartPush);
      });
      tr.append(rankCell, songCell, singerCell, albumCell, timeCell, opsCell);
      return tr;
    }));
    chartEls.pagination.hidden = chartSongs.length <= chartPageSize;
    chartEls.pageLabel.textContent = `第 ${chartPage} 页 / 共 ${pages} 页`;
    chartEls.first.disabled = chartEls.prev.disabled = chartPage <= 1;
    chartEls.next.disabled = chartEls.last.disabled = chartPage >= pages;
  }
  const chartGoPage = (page) => {
    chartPage = page;
    renderChartPage();
    const wrap = document.querySelector('.chart-table-wrap');
    if (wrap) wrap.scrollTop = 0;
    if (window.innerWidth <= 680) window.scrollTo({ top: 0, behavior: 'auto' });
  };
  chartEls.first.addEventListener('click', () => chartGoPage(1));
  chartEls.prev.addEventListener('click', () => chartGoPage(chartPage - 1));
  chartEls.next.addEventListener('click', () => chartGoPage(chartPage + 1));
  chartEls.last.addEventListener('click', () => chartGoPage(Math.ceil(chartSongs.length / chartPageSize)));
  chartEls.playAll.addEventListener('click', () => queueSongs(chartSongs.slice(), chartEls.playAll));
  chartEls.pushAll.addEventListener('click', () => pushAllSpeaker(chartSongs.slice(), chartEls.pushAll));


  // ===== 歌单页：平台 / 分类 / 排序 / 搜索 / 卡片 =====
  const plEls = {
    platforms: $('pl-platforms'), tag: $('pl-tag'), sorts: $('pl-sorts'),
    query: $('pl-query'), search: $('pl-search'), alert: $('pl-alert'),
    browse: $('pl-browse'), hero: $('pl-hero'), grid: $('pl-grid'), empty: $('pl-empty'),
    pagination: $('pl-pagination'), page: $('pl-page'), prev: $('pl-prev'), next: $('pl-next'),
    detail: $('pl-detail')
  };
  // SSOT for the playlist page; controls are derived by paintPlaylistControls().
  const pl = { source: 'tx', tag: '', sort: '', q: '', page: 1, hasMore: false, total: 0, tags: [], sorts: [], loaded: false, tagsFor: '' };
  let plSeq = 0;
  for (const [id, label] of [['tx', 'QQ'], ['wy', '网易云'], ['kg', '酷狗'], ['kw', '酷我'], ['mg', '咪咕']]) {
    const button = element('button', '', label);
    button.type = 'button'; button.dataset.source = id;
    button.addEventListener('click', () => {
      if (pl.source === id) return;
      pl.source = id; pl.tag = ''; pl.sort = ''; pl.q = ''; plEls.query.value = '';
      loadPlaylists(1, true);
    });
    plEls.platforms.append(button);
  }
  function paintPlaylistControls() {
    for (const b of plEls.platforms.children) b.setAttribute('aria-pressed', String(b.dataset.source === pl.source));
    plEls.sorts.replaceChildren(...pl.sorts.map((sort) => {
      const button = element('button', '', sort.name);
      button.type = 'button';
      button.setAttribute('aria-pressed', String(String(sort.id) === pl.sort));
      button.addEventListener('click', () => { pl.sort = String(sort.id); pl.q = ''; plEls.query.value = ''; loadPlaylists(1); });
      return button;
    }));
    const current = plEls.tag.value;
    plEls.tag.replaceChildren(new Option('全部分类', ''),
      ...pl.tags.map((tag) => new Option(tag.name, String(tag.id))));
    plEls.tag.value = [...plEls.tag.options].some((o) => o.value === pl.tag) ? pl.tag : '';
    if (current !== plEls.tag.value && pl.tag) pl.tag = plEls.tag.value;
  }
  plEls.tag.addEventListener('change', () => { pl.tag = plEls.tag.value; pl.q = ''; plEls.query.value = ''; loadPlaylists(1); });
  const runPlaylistSearch = () => { pl.q = plEls.query.value.trim(); loadPlaylists(1); };
  plEls.search.addEventListener('click', runPlaylistSearch);
  plEls.query.addEventListener('keydown', (event) => { if (event.key === 'Enter') runPlaylistSearch(); });
  plEls.prev.addEventListener('click', () => { if (pl.page > 1) loadPlaylists(pl.page - 1); });
  plEls.next.addEventListener('click', () => { if (pl.hasMore) loadPlaylists(pl.page + 1); });

  function playlistCard(item, hero = false) {
    const button = element('button', hero ? 'pl-hero-card' : 'pl-item');
    button.type = 'button';
    button.setAttribute('aria-label', `打开歌单：${item.name}`);
    const coverWrap = element('span', 'pl-cover-wrap');
    coverWrap.append(coverBox(item));
    if (!hero && item.playCount) coverWrap.append(element('span', 'pl-plays', `▶ ${item.playCount}`));
    if (!hero) coverWrap.append(element('span', 'pl-src', labels[item.source || pl.source] || ''));
    const title = element('strong', 'song-marquee marquee-auto');
    if (window.tinggeliziMarquee) window.tinggeliziMarquee.setText(title, item.name); else title.textContent = item.name;
    if (hero) {
      const meta = element('span', 'pl-hero-meta');
      meta.append(element('small', '', `${labels[item.source || pl.source] || ''} · 精选歌单`), title,
        element('span', '', [item.singer, item.count ? `${item.count} 首` : '', item.playCount ? `▶ ${item.playCount}` : ''].filter(Boolean).join(' · ')),
        element('span', 'pl-hero-go', '查看并播放'));
      button.append(coverWrap, meta);
    } else {
      button.append(coverWrap, title,
        element('small', '', [item.singer, item.count ? `${item.count} 首` : ''].filter(Boolean).join(' · ') || labels[item.source || pl.source] || ''));
    }
    button.addEventListener('click', () => openPlaylistDetail(item));
    return button;
  }

  async function loadPlaylists(page = 1, reloadTags = false) {
    const token = ++plSeq;
    pl.page = page;
    plEls.detail.hidden = true;
    plEls.browse.hidden = false;
    plEls.empty.hidden = false;
    plEls.empty.textContent = '正在加载歌单…';
    plEls.alert.textContent = '';
    try {
      if (reloadTags || pl.tagsFor !== pl.source) {
        const meta = await request(`playlist-tags?source=${encodeURIComponent(pl.source)}`).catch(() => ({ tags: [], sorts: [] }));
        if (token !== plSeq) return;
        pl.tags = Array.isArray(meta.tags) ? meta.tags : [];
        pl.sorts = Array.isArray(meta.sorts) && meta.sorts.length ? meta.sorts : [{ id: 'hot', name: '最热' }];
        pl.tagsFor = pl.source;
        if (!pl.sorts.some((sort) => String(sort.id) === pl.sort)) {
          const preferred = pl.sorts.find((sort) => sort.name === '推荐') || pl.sorts.find((sort) => sort.name === '最热') || pl.sorts[0];
          pl.sort = String(preferred.id);
        }
      }
      paintPlaylistControls();
      const params = new URLSearchParams({ source: pl.source, page: String(page) });
      if (pl.q) params.set('q', pl.q);
      else { params.set('sort', pl.sort); if (pl.tag) params.set('tag', pl.tag); }
      const data = await request(`playlists?${params}`);
      if (token !== plSeq) return;
      const items = Array.isArray(data.items) ? data.items : [];
      pl.loaded = true;
      pl.page = Math.max(1, Number(data.page) || page);
      pl.total = Number(data.total) || 0;
      pl.hasMore = Boolean(data.hasMore);
      const pageSize = Number(data.limit) || 0;
      const totalPages = pl.total > 0 && pl.total < 99999 && pageSize > 0
        ? Math.max(1, Math.ceil(pl.total / pageSize)) : 0;
      const heroItem = page === 1 && !pl.q && items.length > 6 ? items[0] : null;
      plEls.hero.hidden = true;
      plEls.hero.replaceChildren();
      const gridItems = heroItem ? items.slice(1) : items;
      window.tinggeliziMarquee?.cleanup(plEls.grid);
      const gridNodes = gridItems.map((item) => {
        const li = element('li');
        li.append(playlistCard(item));
        return li;
      });
      if (heroItem) {
        const li = element('li', 'pl-hero-item');
        li.append(playlistCard(heroItem, true));
        gridNodes.unshift(li);
      }
      plEls.grid.replaceChildren(...gridNodes);
      plEls.grid.scrollTop = 0;
      plEls.empty.hidden = items.length > 0;
      if (!items.length) plEls.empty.textContent = '暂无歌单';
      plEls.pagination.hidden = !(pl.page > 1 || pl.hasMore);
      plEls.page.textContent = totalPages ? `第 ${pl.page} / ${totalPages} 页` : `第 ${pl.page} 页`;
      plEls.prev.disabled = pl.page <= 1;
      plEls.next.disabled = !pl.hasMore;
      window.scrollTo({ top: 0, behavior: 'auto' });
    } catch (error) {
      if (token !== plSeq) return;
      plEls.empty.hidden = false;
      plEls.empty.textContent = '歌单不可用';
      explain(plEls.alert, error);
    }
  }

  async function openPlaylistDetail(item) {
    const token = ++plSeq;
    plEls.alert.textContent = '';
    plEls.browse.hidden = true;
    const backToBrowse = () => {
      plEls.detail.hidden = true;
      plEls.browse.hidden = false;
      window.scrollTo({ top: 0, behavior: 'auto' });
    };
    renderDetailState(plEls.detail, `正在加载「${item.name || '歌单'}」…`, '← 返回歌单', backToBrowse);
    try {
      const result = await fetchEntitySongs(item, token);
      if (!result || token !== plSeq) return;
      renderDetailInto(plEls.detail, item, result.entity, result.list, '← 返回歌单', backToBrowse);
    } catch (error) {
      if (token !== plSeq) return;
      explain(plEls.alert, error);
      renderDetailState(plEls.detail, '加载失败，请重试或返回。', '← 返回歌单', backToBrowse,
        () => openPlaylistDetail(item));
    }
  }
  window.addEventListener('playlists-open', () => {
    loadBase();
    if (!pl.loaded) loadPlaylists(1, true);
  });
  if (location.hash === '#playlists') loadPlaylists(1, true);

  // Favorites row click in speaker output: reuse pushSong so the
  // deviceId/notice/queue handling stays in one place.
  window.addEventListener('online-push', (event) => {
    const detail = event.detail || {};
    if (!detail.searchId) return;
    pushSong({ id: detail.searchId, name: detail.name || '' }, element('button', '', '小爱'));
  });

  window.addEventListener('online-push-all', (event) => {
    const ids = event.detail?.ids || [];
    if (ids.length) pushAllSpeaker(ids.map((id) => ({ id })), element('button', '', '播放全部'));
  });
  window.addEventListener('online-favorite-resolve', (event) => {
    resolveQueuedTrack(event.detail?.queueId, event.detail?.searchId);
  });

  for (const button of typeButtons) {
    button.addEventListener('click', () => {
      nav.type = button.dataset.type;
      nav.detail = null; nav.returnTo = null; detailBox.hidden = true;
      paintNav();
      if (query.value.trim()) runSearch(1);
      else resetResults('暂无结果');
    });
  }
  window.addEventListener('tinggelizi-now', (event) => {
    const name = event.detail?.name || '';
    if (name === nowName) return;
    nowName = name;
    for (const row of songs.querySelectorAll('.lx-song')) {
      const title = row.querySelector('.lx-song-text strong');
      row.classList.toggle('playing', Boolean(title) && title.firstChild?.textContent === nowName);
    }
  });

  paintNav();
  const startCharts = location.hash === '#charts';
  if (startCharts) loadChartBoards();
  try {
    const saved = (startCharts || location.hash === '#playlists') ? null : JSON.parse(localStorage.getItem(searchStorageKey) || 'null');
    if (saved && typeof saved.term === 'string' && saved.term.trim() && labels[saved.source]) {
      query.value = saved.term.trim().slice(0, 120);
      nav.source = saved.source;
      nav.type = 'song';
      paintNav();
      runSearch(Math.max(1, Math.min(10000, Number(saved.page) || 1)));
    }
  } catch { /* malformed or unavailable storage must not block search */ }
  loadBase();
  window.addEventListener('charts-open', () => {
    loadBase();
    if (!chartLoaded) loadChartBoards();
  });
  window.addEventListener('online-open', () => {
    loadBase();
    if (!query.value.trim() && document.body.dataset.view === 'online') query.focus();
  });
})();
