const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const html = readFileSync(join(__dirname, '..', 'index.html'), 'utf8');

function openSourceModal() {
  const nodes = new Map();
  const listeners = new Map();
  const makeNode = id => ({
    id, hidden: true, scrollTop: 173, focused: false,
    addEventListener(type, callback) { listeners.set(`${id}:${type}`, callback); },
    focus() { this.focused = true; },
  });
  const modal = makeNode('source-modal');
  const card = makeNode('source-modal-card');
  modal.querySelector = selector => selector === '.source-modal-card' ? card : null;
  nodes.set('source-modal', modal);
  for (const id of ['pet-source-settings', 'source-modal-close', 'lx-source-refresh']) nodes.set(id, makeNode(id));
  const start = html.indexOf("      $('pet-source-settings').addEventListener('click', () => {");
  const end = html.indexOf("      $('source-modal-close').addEventListener", start);
  assert.ok(start >= 0 && end > start, 'source modal open handler must remain in index.html');
  const handler = html.slice(start, end);
  const sandbox = {
    $: id => nodes.get(id),
    closeMenu() {},
    window: { dispatchEvent() {} },
    CustomEvent: class { constructor(type) { this.type = type; } },
  };
  vm.runInNewContext("const sourceModal = $('source-modal'); " + handler, sandbox, { filename: 'index.html:source-modal-open' });
  listeners.get('pet-source-settings:click')();
  return { modal, card, close: nodes.get('source-modal-close'), refresh: nodes.get('lx-source-refresh') };
}

test('opening the source settings sheet keeps its header at the top on mobile', () => {
  const { modal, card, close, refresh } = openSourceModal();
  assert.equal(modal.hidden, false);
  assert.equal(card.scrollTop, 0, 'opening must reset a previously scrolled sheet');
  assert.equal(close.focused, true, 'focus should stay on the visible close control');
  assert.equal(refresh.focused, false, 'refresh focus must not scroll the mobile sheet');
});
