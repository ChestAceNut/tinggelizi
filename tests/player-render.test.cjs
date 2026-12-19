const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

// Run the real event handler and render chain without a browser, network or speaker.
const html = readFileSync(join(__dirname, '..', 'index.html'), 'utf8');
function between(start, end) {
  const from = html.indexOf(start);
  assert.notEqual(from, -1, `Missing production boundary: ${start}`);
  const to = html.indexOf(end, from + start.length);
  assert.notEqual(to, -1, `Missing production boundary: ${end}`);
  return html.slice(from, to);
}

class Element {
  constructor(tag = 'div') {
    this.tagName = tag; this.children = []; this.dataset = {}; this.attributes = {};
    this.className = ''; this._text = ''; this.isConnected = true;
    this.style = { setProperty() {}, removeProperty() {} };
    this.classList = {
      contains: name => this.className.split(/\s+/).includes(name),
      add: name => { if (!this.classList.contains(name)) this.className += ` ${name}`; },
      remove: name => { this.className = this.className.split(/\s+/).filter(n => n !== name).join(' '); }
    };
  }
  get textContent() { return this._text + this.children.map(child => child.textContent).join(''); }
  set textContent(value) { this._text = String(value); this.children = []; }
  append(...children) { this.children.push(...children); }
  replaceChildren(...children) { this._text = ''; this.children = [...children]; }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  removeAttribute(name) { delete this.attributes[name]; }
  addEventListener() {}
  querySelector(selector) {
    const name = selector.replace(':scope > ', '');
    const direct = this.children.find(child => name.startsWith('.')
      ? child.classList.contains(name.slice(1)) : child.tagName === name);
    if (direct || selector.startsWith(':scope > ')) return direct || null;
    for (const child of this.children) {
      const found = child.querySelector(selector);
      if (found) return found;
    }
    return null;
  }
  scrollTo() {}
}

function makePlayer({ restore = false } = {}) {
  let clockMs = 1000;
  const nodes = new Map();
  const $ = id => { if (!nodes.has(id)) nodes.set(id, new Element()); return nodes.get(id); };
  $('now-title').textContent = '暂无播放';
  $('now-lyric').textContent = '暂无播放';
  const playIcon = new Element('svg');
  playIcon.append(new Element('use'));
  $('play').append(playIcon);
  const listeners = new Map();
  const requests = [];
  const window = {
    MiHome: { acceptSnapshot: () => true, refreshPlayback() {} },
    addEventListener(name, handler) { listeners.set(name, handler); }
  };
  const sandbox = {
    $, window, URLSearchParams, initialRestore: restore, performance: { now: () => clockMs },
    document: { visibilityState: 'visible', createElement: tag => new Element(tag), createElementNS: (_, tag) => new Element(tag) },
    requestAnimationFrame: () => 1, setTimeout: () => 1, clearTimeout() {},
    localStorage: { setItem() {} },
    sessionStorage: { setItem() {} },
    fetch(url) {
      assert.ok(url.startsWith('/api/mihome/lyrics?'));
      let resolve, reject;
      const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
      requests.push({ url, resolve, reject });
      return promise;
    },
    renderQueue() {}, paintLoopMode() {}, paintVolume() {}, paintPet() {}, paintOutput() {}, toast() {},
    ensureLyricClock() {}, marqueeMeasure() {},
    speakerControl() { throw new Error('Tests must not control a speaker'); }
  };
  const setup = [
    'const library = new Map();',
    html.split('\n').find(line => line.trimStart().startsWith('const state = ')),
    html.split('\n').find(line => line.trimStart().startsWith('const speakerMode = ')),
    "const NS = 'http://www.w3.org/2000/svg';",
    "const player = $('player'), seek = $('seek'), npArt = $('np-art'), npTitle = $('np-title'), lyricScroll = $('lyric-scroll');",
    'const media = { paused: true, readyState: 0, currentTime: 0, duration: NaN };',
    "let activeMedia = '', lyricUserScrollUntil = 0, loopSeedAttempted = false, lastQueueMessage = '';",
    "const lyricState = { key: '', lines: [], active: -1, request: 0, retryAt: 0 };",
    'const speakerTitleCache = new Map(), marqueeEls = new Set();',
    'let restoreSpeaker = initialRestore, pendingPushSpeaker = false, volumeSend;',
    between('    function cacheSpeakerStatus(', '    const positionOf ='),
    html.split('\n').find(line => line.trimStart().startsWith('const positionOf = ')),
    between('    function cleanSongName(', '    const marqueeReduced ='),
    between('    function setMarqueeText(', '    const marqueeObserver ='),
    between('    function setNowTitle(', '    let activeMedia ='),
    between('    function paintSpeakerArtwork(', '    function loadLyrics('),
    between('    function loadLyrics(', '    // Single playback clock:'),
    between('    const speakerClock =', '    let lyricUserScrollUntil ='),
    between('    function paintLyrics(', '    let lyricClockRaf ='),
    between('    function el(', '    function cover('),
    between('    function cover(', '    function time('),
    between('    function time(', '    function toast('),
    between('    function paintRange(', '    function paintPet('),
    between('    function paintPlayer(', '    function paintOutput('),
    between('    function applySpeakerQueue(', '    function unifiedEntries('),
    between("    window.addEventListener('mihome-selection',", "    window.addEventListener('speaker-volume',"),
    between("    window.addEventListener('mihome-playback',", "    window.addEventListener('speaker-queue',"),
    between("    window.addEventListener('speaker-queue',", "    window.addEventListener('speaker-queue-optimistic',"),
    'globalThis.playerTest = { state, lyricState, paintPlayer, paintTime, library };'
  ].join('\n');
  vm.runInNewContext(setup, sandbox, { filename: 'index.html:player-render' });
  const { state, lyricState, paintPlayer, paintTime, library } = sandbox.playerTest;
  const device = { id: 'test-speaker', name: 'Test XiaoAi', presence: 'online' };
  state.output = restore ? 'local' : 'speaker';
  state.speaker = restore ? null : device;
  function select() { listeners.get('mihome-selection')({ detail: device }); }
  function queue(entry) {
    listeners.get('speaker-queue')({ detail: { selectedDevice: device.id, queueRevision: 2,
      queue: [entry], queueIndex: 0, queueLoopType: 2, queueLoopKnown: true } });
  }
  function playback(overrides = {}) {
    listeners.get('mihome-playback')({ detail: {
      selectedDevice: 'test-speaker', queueRevision: 1, queue: [], queueIndex: -1,
      queueLoopType: 2, queueLoopKnown: true, queueStopped: false, queueFinished: false,
      audioId: 'test-audio', title: '爆炸 - 超级市场', name: '爆炸', artist: '超级市场',
      status: 1, positionMs: 117000, durationMs: 401000, volume: 10, ...overrides
    } });
  }
  async function lyrics(data) {
    requests.at(-1).resolve({ ok: true, json: async () => data });
    await new Promise(setImmediate);
  }
  return { $, state, lyricState, playback, lyrics, requests, paintPlayer, paintTime, library,
    select, queue, advance: ms => { clockMs += ms; } };
}

test('speaker status updates visible dock metadata before lyrics arrive', () => {
  const p = makePlayer();
  p.playback();
  assert.equal(p.$('now-title').textContent, '爆炸', 'Status must reach the real player renderer');
  assert.equal(p.$('elapsed').textContent, '01:57');
  assert.equal(p.$('total').textContent, '06:41');
  assert.equal(p.$('player').dataset.playing, 'true');
  assert.equal(p.$('now-lyric').textContent, '爆炸', 'Visible dock must not remain 暂无播放');
  assert.equal(p.$('now-lyric-next').textContent, '超级市场');
});

test('empty lyrics still show the current song and artist', async () => {
  const p = makePlayer();
  p.playback();
  await p.lyrics({ lyric: '' });
  assert.equal(p.$('now-lyric').textContent, '爆炸');
  assert.equal(p.$('now-lyric-next').textContent, '超级市场');
});

test('a failed lyric request does not hide current playback metadata', async () => {
  const p = makePlayer();
  p.playback();
  p.requests[0].reject(new Error('lyrics unavailable'));
  await new Promise(setImmediate);
  assert.equal(p.$('now-lyric').textContent, '爆炸');
  assert.equal(p.$('lyric-scroll').textContent, '歌词加载失败');
});

test('before the first lyric timestamp the dock falls back to current metadata', async () => {
  const p = makePlayer();
  p.playback({ positionMs: 0 });
  await p.lyrics({ lyric: '[00:10.00]第一行歌词\n[00:20.00]第二行歌词' });
  assert.equal(p.$('now-lyric').textContent, '爆炸');
  assert.equal(p.$('now-lyric-next').textContent, '超级市场');
});

test('a new song replaces fallback metadata even while the active lyric index stays -1', () => {
  const p = makePlayer();
  p.playback();
  p.playback({ audioId: 'second-audio', title: '第二首 - 另一位歌手', name: '第二首', artist: '另一位歌手', positionMs: 0 });
  assert.equal(p.$('now-lyric').textContent, '第二首');
  assert.equal(p.$('now-lyric-next').textContent, '另一位歌手');
});

test('real timed lyrics retain line selection and do not rebuild an unchanged marquee', async () => {
  const p = makePlayer();
  p.playback({ positionMs: 15000 });
  await p.lyrics({ lyric: '[00:10.00]第一行歌词\n[00:20.00]第二行歌词' });
  assert.equal(p.$('now-lyric').textContent, '第一行歌词');
  assert.equal(p.$('now-lyric-next').textContent, '第二行歌词');
  const content = p.$('now-lyric').children[0];
  p.paintTime();
  assert.equal(p.$('now-lyric').children[0], content);
  assert.equal(p.$('lyric-scroll').children[0].attributes['aria-current'], 'true');
});

const queuedTrack = { queueId: 'queue-1', index: 0, current: true, audioId: 'test-audio',
  title: '爆炸 - 超级市场', name: '爆炸', artist: '超级市场', durationMs: 401000 };

test('restoring a selected speaker adopts its existing playback position immediately', () => {
  const p = makePlayer({ restore: true });
  p.select();
  p.playback({ queue: [queuedTrack], queueIndex: 0 });
  assert.equal(p.state.speakerStatus.positionMs, 117000);
  assert.equal(p.$('elapsed').textContent, '01:57');
  p.advance(10000);
  p.playback({ queue: [queuedTrack], queueIndex: 0, positionMs: 127000 });
  assert.equal(p.$('elapsed').textContent, '02:07');
});

test('metadata changes on an observed song do not restart its playback clock', () => {
  const p = makePlayer();
  p.playback({ queue: [queuedTrack], queueIndex: 0 });
  p.advance(2500);
  p.playback({ queue: [queuedTrack], queueIndex: 0, title: '爆炸', positionMs: 119500 });
  assert.equal(p.state.speakerStatus.positionMs, 119500);
  assert.equal(p.$('elapsed').textContent, '01:59');
});

test('enriching the same queue item does not arm new-track protection', () => {
  const p = makePlayer();
  p.playback({ queue: [queuedTrack], queueIndex: 0 });
  p.advance(3000);
  const enriched = { ...queuedTrack, title: '爆炸', artist: '修正后的歌手' };
  p.playback({ queue: [enriched], queueIndex: 0, title: enriched.title,
    artist: enriched.artist, positionMs: 120000 });
  assert.equal(p.state.speakerStatus.positionMs, 120000);
  assert.equal(p.$('elapsed').textContent, '02:00');
});

test('replaying the same audio in a distinct queue item still starts a fresh clock', () => {
  const p = makePlayer();
  p.playback({ queue: [queuedTrack], queueIndex: 0 });
  const repeated = { ...queuedTrack, queueId: 'queue-repeat', index: 1 };
  p.queue(repeated);
  p.advance(2000);
  p.playback({ queue: [repeated], queueIndex: 0, positionMs: 117000 });
  assert.equal(p.state.speakerStatus.positionMs, 2000);
  assert.equal(p.$('elapsed').textContent, '00:02');
});

test('a newly dispatched queue item still rejects the previous song clock', () => {
  const p = makePlayer();
  p.playback({ queue: [queuedTrack], queueIndex: 0 });
  const next = { ...queuedTrack, queueId: 'queue-2', index: 1, audioId: 'second-audio',
    title: '第二首 - 另一位歌手', name: '第二首', artist: '另一位歌手' };
  p.queue(next);
  assert.equal(p.$('elapsed').textContent, '00:00');
  p.advance(2000);
  p.playback({ queue: [next], queueIndex: 0, audioId: next.audioId, title: next.title,
    name: next.name, artist: next.artist, positionMs: 117000 });
  assert.equal(p.state.speakerStatus.positionMs, 2000);
  assert.equal(p.$('elapsed').textContent, '00:02');
});
