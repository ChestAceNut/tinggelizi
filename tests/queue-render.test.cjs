const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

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
    this.tagName = tag.toLowerCase(); this.children = []; this.dataset = {}; this.attributes = {};
    this.className = ''; this._text = ''; this.isConnected = true; this.clientWidth = 120; this.parentElement = null;
    this.style = { setProperty(name, value) { this[name] = String(value); }, removeProperty(name) { delete this[name]; } };
    this.classList = {
      contains: name => this.className.split(/\s+/).includes(name),
      add: name => { if (!this.classList.contains(name)) this.className = `${this.className} ${name}`.trim(); },
      remove: name => { this.className = this.className.split(/\s+/).filter(item => item !== name).join(' '); }
    };
  }
  get textContent() { return this._text + this.children.map(child => child.textContent).join(''); }
  set textContent(value) { this.children.forEach(child => { child.parentElement = null; }); this.children = []; this._text = String(value); }
  append(...children) { children.forEach(child => { child.parentElement = this; this.children.push(child); }); }
  replaceChildren(...children) { this.textContent = ''; this.append(...children); }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  removeAttribute(name) { delete this.attributes[name]; }
  querySelector(selector) {
    const direct = selector.startsWith(':scope > ');
    const query = direct ? selector.slice(9) : selector;
    const className = query.match(/\.([\w-]+)/)?.[1];
    const isMatch = node => className ? node.classList.contains(className) : node.tagName === query.toLowerCase();
    const search = nodes => { for (const node of nodes) { if (isMatch(node)) return node; const nested = search(node.children); if (nested) return nested; } return null; };
    return search(direct ? this.children : this.children);
  }
  querySelectorAll(selector) {
    const className = selector.match(/\.([\w-]+)/)?.[1];
    const hidden = selector.includes('aria-hidden=\"true\"');
    return this.children.filter(node => (!className || node.classList.contains(className)) && (!hidden || node.attributes['aria-hidden'] === 'true'));
  }
  closest(tag) { for (let node = this.parentElement; node; node = node.parentElement) if (node.tagName === tag) return node; return null; }
  getBoundingClientRect() { return { width: this.textContent.length * 8, height: 20 }; }
}

function renderQueueTitle(title) {
  const frames = [];
  const sandbox = {
    Element,
    document: { createElement: tag => new Element(tag) },
    window: { matchMedia: () => ({ matches: false }) },
    getComputedStyle: () => ({ paddingLeft: '0px', paddingRight: '0px' }),
    requestAnimationFrame: callback => frames.push(callback),
    marqueeEls: new Set(), marqueeObserver: { observe() {} }, npTitle: new Element('h2')
  };
  const setup = [
    "const marqueeReduced = window.matchMedia('(prefers-reduced-motion: reduce)');",
    between('    function el(', '    function cover('),
    between('    function marqueeMeasure(', '    function setMarqueeText('),
    between('    function setMarqueeText(', '    const marqueeObserver ='),
    between('    function textBlock(', '    function renderList('),
    "globalThis.renderQueueText = title => textBlock({ name: title, artist: 'Artist' }, 'queue');"
  ].join('\n');
  vm.runInNewContext(setup, sandbox, { filename: 'index.html:queue-render' });
  const block = sandbox.renderQueueText(title);
  while (frames.length) frames.shift()();
  return block.children[0].children[0];
}

function displayRules() {
  const css = [...html.matchAll(/<style[^>]*>([\s\S]*?)<\/style>/gi)].map(match => match[1]).join('\n').replace(/\/\*[\s\S]*?\*\//g, '');
  const rules = [];
  for (const match of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    const display = match[2].match(/(?:^|;)\s*display\s*:\s*([^;\s]+)/i)?.[1];
    if (!display) continue;
    for (const selector of match[1].split(',')) {
      if (!selector.trim().startsWith('@')) rules.push({ selector: selector.trim(), display, order: rules.length });
    }
  }
  return rules;
}

function matchesCompound(selector, element) {
  if (!selector || /[:#[\]~+*]/.test(selector)) return false;
  const tag = selector.match(/^[a-z][\w-]*/i)?.[0];
  if (tag && element.tagName !== tag.toLowerCase()) return false;
  for (const [, className] of selector.matchAll(/\.([\w-]+)/g)) if (!element.classList.contains(className)) return false;
  return Boolean(tag || /\.[\w-]+/.test(selector));
}

function matchesSelector(selector, element) {
  const childParts = selector.split(/\s*>\s*/);
  if (childParts.length === 2) return matchesCompound(childParts[1], element) && matchesCompound(childParts[0], element.parentElement);
  const parts = selector.split(/\s+/);
  if (parts.length === 2) {
    if (!matchesCompound(parts[1], element)) return false;
    for (let parent = element.parentElement; parent; parent = parent.parentElement) if (matchesCompound(parts[0], parent)) return true;
    return false;
  }
  return matchesCompound(selector, element);
}

function specificity(selector) {
  const classes = (selector.match(/\.[\w-]+/g) || []).length;
  const withoutClasses = selector.replace(/\.[\w-]+/g, '');
  const types = (withoutClasses.match(/[a-z][\w-]*/gi) || []).length;
  return [0, classes, types];
}

function computedDisplay(element) {
  let winner = null;
  for (const rule of displayRules()) {
    if (!matchesSelector(rule.selector, element)) continue;
    const candidate = { ...rule, specificity: specificity(rule.selector) };
    const comparison = winner ? candidate.specificity.findIndex((value, index) => value !== winner.specificity[index]) : -1;
    if (!winner || (comparison >= 0 && candidate.specificity[comparison] > winner.specificity[comparison]) || (comparison < 0 && candidate.order > winner.order)) winner = candidate;
  }
  return winner?.display || 'inline';
}

test('a long queue title scrolls horizontally instead of repeating on two lines', () => {
  const title = 'A deliberately long queue title that needs scrolling';
  const content = renderQueueTitle(title);
  assert.equal(content.children.length, 2, 'Overflowing title should have one scrolling copy');
  assert.equal(content.children[0].textContent, title);
  assert.equal(content.children[1].textContent, title);
  assert.equal(content.children[1].attributes['aria-hidden'], 'true');
  const display = computedDisplay(content);
  const visibleLines = display === 'inline-flex' ? 1 : content.children.length;
  assert.equal(visibleLines, 1, `Queue title and marquee copy render on ${visibleLines} vertical lines (computed display: ${display})`);
});

test('a short queue title does not create a scrolling copy', () => {
  const content = renderQueueTitle('短标题');
  assert.equal(content.children.length, 1);
});