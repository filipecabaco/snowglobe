// The workspace controls' suspend (session-ui.js), on a page of stand-in elements
const { test } = require('node:test');
const assert = require('node:assert/strict');

// Just enough of a page for SnowglobeSessionUI: every element a stand-in
function element() {
  return {
    disabled: false, hidden: false, inert: false, open: false, value: '', textContent: '', title: '', dataset: {},
    querySelector: () => element(), querySelectorAll: () => [], contains: () => false, addEventListener() {},
    replaceChildren() {}, focus() {},
  };
}
const elements = new Map();
Object.assign(globalThis, {
  document: { getElementById: (id) => { if (!elements.has(id)) elements.set(id, element()); return elements.get(id); },
    addEventListener() {}, activeElement: null, body: null, hidden: false },
  location: { href: 'https://x.example/python/agent.html', origin: 'https://x.example' },
  addEventListener() {},
  requestAnimationFrame: (fn) => setTimeout(fn, 0),
});
require('./sessions.js');
require('./session-ui.js');
const S = globalThis.SnowglobeSessions;

// A stopped machine, and a store that keeps its own copies (as IndexedDB and a folder do)
function setup({ storeFails = false } = {}) {
  const ui = new globalThis.SnowglobeSessionUI({ build: 'b', memory: 256, cpus: 1, network: 'none', scope: '/python/agent' });
  const kept = new Map();
  ui.browser = { settings: async () => {} };
  ui.store = {
    put: async (c) => {
      if (storeFails) throw new Error('quota');
      kept.set(c.id, { ...c, state: new Blob([await c.state.arrayBuffer()]) });
    },
    get: async (id) => kept.get(id),
  };
  ui.active = { version: 1, id: 'w1', name: 'Workspace', config: ui.config };
  ui.vm = { running: false, stop: async () => {}, run() {}, save_state: async () => new Uint8Array([1, 2, 3, 4]) };
  return { ui, kept };
}

test('suspend: what wakes the machine, and this.active, are the copy read back from the store, not the one captured', async () => {
  const { ui, kept } = setup();
  const c = await ui.suspend();
  const stored = kept.get('w1');
  assert.equal(c, stored, 'the wake restores from the copy in the store');
  assert.equal(ui.active, stored, 'this.active holds no copy of its own');
  assert.equal(ui.vm, null);
  assert.deepEqual(new Uint8Array(await (await S.stateBlob(c)).arrayBuffer()), new Uint8Array([1, 2, 3, 4]));
});

test('suspend: kept in the page when the store refuses it, the wake still has it', async () => {
  const { ui } = setup({ storeFails: true });
  const before = ui.active;
  const c = await ui.suspend();
  assert.deepEqual(new Uint8Array(await (await S.stateBlob(c)).arrayBuffer()), new Uint8Array([1, 2, 3, 4]));
  assert.equal(ui.active, before, 'not saved: the workspace is still the last one saved');
});

test('suspend: nothing goes on the tape from the capture to the wake', async () => {
  const { ui } = setup();
  ui.record(new Uint8Array([65]));
  const c = await ui.suspend();
  // The old machine's last words and a resize, after the capture: not on the tape
  ui.record(new Uint8Array([66]));
  ui.resize(100, 40);
  ui.resume({ running: true, stop: async () => {}, run() {} });
  ui.record(new Uint8Array([67]));
  const tape = S.consoleEvents(await new Blob(ui.records).arrayBuffer());
  const printed = tape.filter((e) => e.bytes).map((e) => String.fromCharCode(...e.bytes)).join('');
  assert.equal(printed, 'AC');
  assert.ok(!tape.some((e) => e.cols === 100), 'no resize while asleep');
  assert.deepEqual(S.consoleEvents(await c.console.arrayBuffer()).filter((e) => e.bytes).map((e) => String.fromCharCode(...e.bytes)), ['A'],
    'the state saved and its tape agree');
});

// A page with enough of a DOM for what the UI adds: elements it makes, and dialogs it opens
function dom() {
  const make = (tag) => {
    const listeners = {};
    const node = { ...element(), tag, children: [], returnValue: '', className: '', parent: null,
      setAttribute() {}, focus() {},
      append(...c) { node.children.push(...c); },
      after(...c) { node.following = c; },
      replaceChildren(...c) { node.children = c; },
      addEventListener(type, fn) { (listeners[type] ??= []).push(fn); },
      fire(type, e = {}) { for (const fn of listeners[type] ?? []) fn(e); },
      showModal() { dialogs.push(node); },
      close(value) { node.returnValue = value; node.fire('close'); },
      remove() {},
    };
    return node;
  };
  const dialogs = [];
  const find = (n, fn) => (fn(n) ? n : (n.children ?? []).reduce((r, c) => r ?? find(c, fn), null));
  document.createElement = make;
  document.body = make('body');
  // The page's elements, made anew: the UI built after this gets ones it can add to
  elements.clear();
  document.getElementById = (id) => { if (!elements.has(id)) elements.set(id, make('div')); return elements.get(id); };
  const buttons = () => (elements.get('session-hint').following?.[0]?.children ?? []);
  const answer = async (label) => {
    for (let i = 0; i < 20 && !dialogs.length; i++) await new Promise((r) => setImmediate(r));
    const d = dialogs.shift();
    find(d, (n) => n.tag === 'button' && n.textContent === label).fire('click');
    return d;
  };
  return { buttons, answer, find };
}

test('a crash after the machine runs never reloads the page; saving goes off and the last save is offered', () => {
  const d = dom();
  const { ui } = setup();
  ui.store.list = async () => [];
  ui.active = { id: 'w1', name: 'Workspace', savedAt: 1, state: new Blob(['x']) };
  let refreshed = 0;
  const realWarn = console.warn;
  console.warn = () => {};
  try { assert.equal(ui.startFailure(new Error('unreachable'), { running: true, refresh: () => refreshed++ }), null); }
  finally { console.warn = realWarn; }
  assert.equal(refreshed, 0);
  assert.deepEqual(ui.stopped({ reason: 'fault', message: 'CPU 0 crashed' }, { user: false }), ['error', 'crashed: CPU 0 crashed']);
  assert.equal(ui.blocked, true);
  assert.match(elements.get('session-hint').textContent, /CPU 0 crashed/);
  assert.deepEqual(d.buttons().map((b) => b.textContent), ['Restart from last save', 'Download last save']);
});

test('a machine with a kernel that powers off saves nothing over the last save', () => {
  dom();
  const { ui } = setup();
  assert.deepEqual(ui.stopped({ reason: 'poweroff' }, { user: false }), ['stopped', 'powered off']);
  assert.equal(ui.blocked, true);
});

test('saved work from before the demo changed offers a backup of it, or a fresh start', async () => {
  const d = dom();
  const ui = new globalThis.SnowglobeSessionUI({ build: 'new', memory: 256, cpus: 1, network: 'none', scope: '/python/' });
  const saved = { version: 1, id: 'w1', name: 'W', savedAt: 1, config: { build: 'old' }, state: new Blob(['x']) };
  const orig = { acquireLock: S.acquireLock, open: S.BrowserStore.open };
  S.acquireLock = async () => () => {};
  S.BrowserStore.open = async () => ({ settings: async () => ({ active: 'w1' }), get: async () => saved, list: async () => [] });
  try { assert.equal(await ui.prepare(), false); } finally { S.acquireLock = orig.acquireLock; S.BrowserStore.open = orig.open; }
  assert.match(elements.get('session-hint').textContent, /demo was updated/);
  assert.deepEqual(d.buttons().map((b) => b.textContent), ['Download backup', 'Start fresh']);
});

test('confirming and naming are dialogs in the page', async () => {
  const d = dom();
  const { ui } = setup();
  let yes = ui.confirm('Sure?', { yes: 'Do it' });
  await d.answer('Cancel');
  assert.equal(await yes, false);
  yes = ui.confirm('Sure?', { yes: 'Do it' });
  await d.answer('Do it');
  assert.equal(await yes, true);
  const name = ui.prompt('Workspace name:', 'My workspace', { yes: 'Create' });
  await d.answer('Create');
  assert.equal(await name, 'My workspace');
  const none = ui.prompt('Workspace name:', 'x', { yes: 'Create' });
  await d.answer('Cancel');
  assert.equal(await none, null);
});

test('an action\'s button, disabled while it runs, gets the focus back unless something else took it', async () => {
  dom();
  const { ui } = setup();
  let focused = 0;
  const opener = { focus() { focused++; document.activeElement = opener; } };
  const run = async (end) => {
    document.activeElement = opener;
    await ui.operation(async () => { document.activeElement = end; }); // as a dialog closed over a disabled button leaves it
  };
  try {
    await run(document.body);
    assert.equal(focused, 1);
    assert.equal(document.activeElement, opener);
    await run({});
    assert.equal(focused, 1, 'focus elsewhere is left there');
  } finally { document.activeElement = null; }
});

test('a machine that stops between a save\'s start and its capture is not saved over the last good save', async () => {
  dom();
  const { ui, kept } = setup();
  const saving = ui.save();
  ui.stopped({ reason: 'fault', message: 'CPU 0 crashed' }, {});
  await assert.rejects(saving, /stopped/);
  assert.equal(kept.size, 0);
});
