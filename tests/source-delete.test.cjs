const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const script = readFileSync(join(__dirname, '..', 'online.js'), 'utf8');

// Exercise the complete production script through DOM clicks and its HTTP boundary.
// No real services, credentials, audio elements or speaker controls are used.
class Element {
  constructor(tag, document) {
    this.tagName = tag.toUpperCase(); this.ownerDocument = document;
    this.children = []; this.parentElement = null; this.dataset = {}; this.attributes = {};
    this.className = ''; this._text = ''; this.value = ''; this.disabled = false; this.hidden = false;
    this.listeners = new Map(); this.style = {}; this.open = false; this.returnValue = '';
    this.classList = {
      contains: name => this.className.split(' ').includes(name),
      add: name => { if (!this.classList.contains(name)) this.className = [this.className, name].filter(Boolean).join(' '); },
      remove: name => { this.className = this.className.split(' ').filter(value => value !== name).join(' '); },
      toggle: (name, force) => { const on = force ?? !this.classList.contains(name); if (on) this.classList.add(name); else this.classList.remove(name); return on; }
    };
  }
  get isConnected() { return this === this.ownerDocument.body || Boolean(this.parentElement?.isConnected); }
  get textContent() { return this._text + this.children.map(child => child.textContent).join(''); }
  set textContent(value) { this.children.forEach(child => { child.parentElement = null; }); this.children = []; this._text = String(value); }
  append(...children) { children.forEach(child => { child.parentElement = this; this.children.push(child); }); }
  appendChild(child) { this.append(child); return child; }
  replaceChildren(...children) { this.textContent = ''; this.append(...children); }
  remove() { if (this.parentElement) this.parentElement.children = this.parentElement.children.filter(child => child !== this); this.parentElement = null; }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  getAttribute(name) { return this.attributes[name] ?? null; }
  removeAttribute(name) { delete this.attributes[name]; }
  addEventListener(type, callback) { if (!this.listeners.has(type)) this.listeners.set(type, []); this.listeners.get(type).push(callback); }
  removeEventListener(type, callback) { this.listeners.set(type, (this.listeners.get(type) || []).filter(item => item !== callback)); }
  dispatch(type, options = {}) {
    const event = { target: this, preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...options };
    for (const callback of this.listeners.get(type) || []) callback(event);
    return event;
  }
  click() { if (!this.disabled) this.dispatch('click'); }
  focus() { if (!this.disabled) this.ownerDocument.activeElement = this; }
  showModal() { this.open = true; }
  close(value = '') { this.open = false; this.returnValue = value; this.dispatch('close'); }
  matches(selector) {
    if (selector === 'dialog[open]') return this.tagName === 'DIALOG' && this.open;
    if (selector.startsWith('.')) return this.classList.contains(selector.slice(1));
    return this.tagName === selector.toUpperCase();
  }
  querySelectorAll(selector) {
    const found = [];
    for (const child of this.children) { if (child.matches(selector)) found.push(child); found.push(...child.querySelectorAll(selector)); }
    return found;
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
}

const settle = () => new Promise(resolve => setImmediate(resolve));
const source = (id, name, enabled = true) => ({ id, name, enabled, author: 'Fixture', version: '1', owner: 'open', isPublic: true });

async function page(options = {}) {
  const ids = new Map();
  const document = {
    activeElement: null,
    createElement(tag) { return new Element(tag, this); },
    getElementById(id) {
      if (!ids.has(id)) { const element = this.createElement('div'); element.id = id; ids.set(id, element); this.body.append(element); }
      return ids.get(id);
    },
    querySelector(selector) { return this.body.querySelector(selector); },
    querySelectorAll(selector) { return this.body.querySelectorAll(selector); },
    addEventListener() {}, removeEventListener() {}
  };
  document.body = document.createElement('body');
  document.body.dataset = { view: 'online', output: 'local' };
  document.activeElement = document.body;
  document.getElementById('lx-admin-password').value = options.password ?? 'fixture-admin';
  const calls = [];
  const fixture = { list: [source('first', '待删除音源'), source('second', '保留音源')], ...options };
  const response = (data, status = 200) => ({ ok: status >= 200 && status < 300, status, json: async () => JSON.parse(JSON.stringify(data)) });
  const fetch = async (url, init = {}) => {
    const method = init.method || 'GET';
    const call = { url, method, headers: init.headers || {}, body: init.body ? JSON.parse(init.body) : null };
    calls.push(call);
    if (url === '/api/mihome/lx') return response({ address: 'http://fixture.invalid', saved: true });
    if (url === '/api/mihome/sources') {
      if (fixture.refreshError && calls.some(item => item.url.endsWith('/source/delete'))) return response({ message: '列表暂时不可用' }, 502);
      const snapshot = response({ sources: fixture.list });
      if (fixture.sourceGate) { const gate = fixture.sourceGate; fixture.sourceGate = null; await gate; }
      return snapshot;
    }
    if (url === '/api/mihome/lx-status') return response({ connected: true });
    if (url === '/api/mihome/source/delete' && method === 'POST') {
      if (fixture.deleteGate) await fixture.deleteGate;
      if (fixture.deleteError) return response(fixture.deleteError, fixture.deleteStatus || 502);
      fixture.list = fixture.list.filter(entry => entry.id !== call.body.id);
      return response({ ok: true });
    }
    throw new Error(`Unexpected fixture request: ${method} ${url}`);
  };
  const window = { addEventListener() {}, dispatchEvent() {}, matchMedia: () => ({ matches: false, addEventListener() {} }) };
  const sandbox = { document, window, fetch, location: { hash: '#online' }, localStorage: { getItem: () => null, setItem() {}, removeItem() {} }, URL, URLSearchParams, Event, CustomEvent, MutationObserver: class { observe() {} }, setTimeout, clearTimeout, console };
  vm.runInNewContext(script, sandbox, { filename: 'online.js' });
  await settle();
  const list = document.getElementById('lx-sources');
  assert.equal(list.children.length, 2, 'Initial sources must load through the real script');
  return { document, fixture, calls, list, id: id => document.getElementById(id),
    dialog: () => document.querySelector('dialog[open]'),
    button: (root, label) => root.querySelectorAll('button').find(button => button.textContent === label),
    mutations: () => calls.filter(call => call.method !== 'GET') };
}

test('deleting a source asks for confirmation and cancel leaves the public list unchanged', async () => {
  const app = await page();
  const remove = app.list.querySelector('.lx-source-delete');
  assert.ok(remove, 'Each source needs a visible delete action');
  assert.equal(remove.getAttribute('aria-label'), '删除音源：待删除音源');
  remove.click(); await settle();
  const dialog = app.dialog();
  assert.ok(dialog, 'A page dialog must appear before deleting');
  assert.ok(dialog.textContent.includes('待删除音源'));
  assert.equal(app.mutations().length, 0);
  app.button(dialog, '取消').click(); await settle();
  assert.equal(app.dialog(), null);
  assert.equal(app.mutations().length, 0);
  assert.equal(app.list.children.length, 2);
  assert.equal(remove.disabled, false);
});

test('confirming a source deletion sends the admin-authenticated request and refreshes the list', async () => {
  const app = await page();
  const remove = app.list.querySelector('.lx-source-delete');
  remove.click(); await settle();
  const dialog = app.dialog();
  app.button(dialog, '确认删除').click(); await settle(); await settle();
  assert.equal(app.dialog(), null);
  assert.equal(app.list.children.length, 1);
  assert.equal(app.list.textContent.includes('保留音源'), true);
  assert.equal(app.id('lx-source-count').textContent, '1 个');
  const request = app.calls.find(call => call.url === '/api/mihome/source/delete');
  assert.deepEqual(request.body, { id: 'first' });
  assert.equal(request.method, 'POST');
  assert.equal(request.headers['X-LX-Password'], 'fixture-admin');
  assert.equal(app.calls.filter(call => call.url === '/api/mihome/sources').length, 2);
  assert.equal(app.id('lx-source-alert').textContent, '已删除：待删除音源');
});

test('a failed source deletion keeps the row and reports the server message', async () => {
  const app = await page({ deleteError: { message: '音源删除失败' }, deleteStatus: 502 });
  app.list.querySelector('.lx-source-delete').click(); await settle();
  app.button(app.dialog(), '确认删除').click(); await settle(); await settle();
  assert.equal(app.dialog(), null);
  assert.equal(app.list.children.length, 2);
  assert.equal(app.id('lx-source-alert').textContent, '音源删除失败');
  assert.equal(app.calls.filter(call => call.url === '/api/mihome/sources').length, 1);
});

test('deleting a source without the admin password opens no confirmation or request', async () => {
  const app = await page({ password: '' });
  app.list.querySelector('.lx-source-delete').click(); await settle();
  assert.equal(app.dialog(), null);
  assert.equal(app.mutations().length, 0);
  assert.equal(app.id('lx-source-alert').textContent, '请先填写管理员密码。');
  assert.equal(app.document.activeElement, app.id('lx-admin-password'));
});

test('pending deletion disables the row and repeated clicks send only one request', async () => {
  let release;
  const app = await page({ deleteGate: new Promise(resolve => { release = resolve; }) });
  const remove = app.list.querySelector('.lx-source-delete');
  const toggle = app.list.querySelector('.lx-switch');
  remove.click(); await settle();
  app.button(app.dialog(), '确认删除').click(); await settle();
  assert.equal(remove.disabled, true);
  assert.equal(toggle.disabled, true);
  for (const id of ['lx-import-url', 'lx-import', 'lx-import-script', 'lx-upload', 'lx-import-file', 'lx-file-button']) {
    assert.equal(app.id(id).disabled, true, `${id} is disabled during deletion`);
  }
  remove.click();
  app.list.children[1].querySelector('.lx-source-delete').click(); await settle();
  assert.equal(app.dialog(), null);
  assert.equal(app.mutations().length, 1);
  release(); await settle(); await settle();
  assert.equal(app.list.children.length, 1);
  for (const id of ['lx-import-url', 'lx-import', 'lx-import-script', 'lx-upload', 'lx-import-file', 'lx-file-button']) {
    assert.equal(app.id(id).disabled, false, `${id} is restored after deletion`);
  }
});

test('successful deletion with a failed refresh reports both outcomes', async () => {
  const app = await page({ refreshError: true });
  app.list.querySelector('.lx-source-delete').click(); await settle();
  app.button(app.dialog(), '确认删除').click(); await settle(); await settle();
  assert.equal(app.fixture.list.length, 1);
  assert.match(app.id('lx-source-alert').textContent, /已删除/);
  assert.match(app.id('lx-source-alert').textContent, /列表.*暂时不可用/);
  assert.equal(app.id('lx-source-refresh').disabled, false);
});

test('deletion waits for an older refresh and then reads the authoritative list again', async () => {
  const app = await page();
  let release;
  app.fixture.sourceGate = new Promise(resolve => { release = resolve; });
  app.id('lx-source-refresh').click(); await settle();
  app.list.querySelector('.lx-source-delete').click(); await settle();
  app.button(app.dialog(), '确认删除').click(); await settle();
  release(); await settle(); await settle(); await settle();
  assert.equal(app.list.children.length, 1);
  assert.equal(app.list.textContent.includes('待删除音源'), false);
  assert.equal(app.calls.filter(call => call.url === '/api/mihome/sources').length, 3);
});

test('deleting the last source clears the count and enabled-source status', async () => {
  const app = await page();
  for (let i = 0; i < 2; i++) {
    app.list.querySelector('.lx-source-delete').click(); await settle();
    app.button(app.dialog(), '确认删除').click(); await settle(); await settle();
  }
  assert.equal(app.list.children.length, 0);
  assert.equal(app.id('lx-source-count').textContent, '暂无音源');
  assert.equal(app.id('side-lx').textContent, '洛雪已连接 · 音源未启用');
});
