const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');

const css = readFileSync(join(__dirname, '..', 'mihome.css'), 'utf8');
const html = readFileSync(join(__dirname, '..', 'index.html'), 'utf8');

test('mobile source rows reserve a visible action column', () => {
  const row = css.match(/\.lx-source\s*\{([^}]*)\}/)?.[1] || '';
  assert.match(row, /display\s*:\s*grid/);
  assert.match(row, /grid-template-columns\s*:/);
  assert.doesNotMatch(row, /flex-wrap\s*:/);
  assert.match(css, /\.lx-source-actions\s*\{[^}]*margin-left\s*:\s*0/);
  assert.match(html, /class="lx-field lx-source-toolbar"/);
});

test('source toolbar keeps refresh beside its label on narrow screens', () => {
  assert.match(css, /\.lx-source-toolbar\s*\{[^}]*display\s*:\s*flex[^}]*justify-content\s*:\s*space-between/);
  assert.match(css, /\.lx-source-toolbar > span\s*\{[^}]*margin-bottom\s*:\s*0/);
});
