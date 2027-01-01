// Static checks of the two views: they need no DOM. Selectors here are what stock-host validation relies on.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { compile } from 'svelte/compiler';

const read = file => readFile(new URL(file, import.meta.url), 'utf8');
const views = await Promise.all(['Page.svelte', 'Dispatch.svelte'].map(read));
const [page, dispatch] = views;
const locales = await Promise.all(['en', 'de'].map(async name => JSON.parse(await read(`locales/${name}.json`))));
const count = (text, part) => text.split(part).length - 1;

test('both views compile without warnings', () => {
  for (const source of views) assert.deepEqual(compile(source, { generate: 'client', css: 'injected' }).warnings, []);
});

test('English and German have the same keys and cover every literal message', () => {
  const [en, de] = locales.map(Object.keys);
  assert.deepEqual(en.toSorted(), de.toSorted());
  const used = views.flatMap(source => [...source.matchAll(/\bt\('([A-Za-z_]+)'/g)].map(match => match[1]));
  assert.ok(used.length > 40);
  assert.deepEqual(used.filter(key => !en.includes(key)), []);
});

test('one Dispatch mount, one preview area per state and the stable selectors', () => {
  // Width changes are CSS only, so a single mount keeps one selection and one review.
  assert.equal(count(page, '<Dispatch '), 1);
  assert.equal(count(page, '{@render previewArea()}'), 1);
  assert.equal(count(dispatch, '{@render preview?.()}'), 1);
  assert.equal(count(dispatch, 'data-review-thumbnail'), 1);
  for (const part of ['role="radiogroup"', 'type="radio"', 'type="file"', 'type="search"', 'data-change-file',
    'data-preview-only', 'data-job-thumbnail', 'data-hms-lens', 'data-hms-blocking', 'data-action="confirm"']) {
    assert.ok(page.includes(part), part);
  }
  for (const part of ['data-dispatch-review ', 'data-dispatch-review-panel', 'data-dispatch-source',
    'data-dispatch-bed', 'data-dispatch-start', 'data-dispatch-cancel']) {
    assert.ok(dispatch.includes(part), part);
  }
  assert.match(dispatch, /const ready = \$derived\([^;]*clearBed/);
});

test('stop stays typed, a review drops the preview and only a requested refresh dismisses uncertainty', () => {
  assert.match(page, /if \(controlAction === 'stop' && controlStopConfirmation !== 'stop'\) return;/);
  assert.match(page, /disabled=\{[^}]*controlAction === 'stop' && controlStopConfirmation !== 'stop'/);
  assert.ok(dispatch.indexOf('onReview();') < dispatch.indexOf('await readDispatchSnapshot(host, currentPrinter, signal);\n'
    + '      if (!fresh.eligible)'));
  assert.ok(page.includes('onReview={() => select(selected)}'));
  const reset = page.slice(page.indexOf('  function reset('), page.indexOf('  function stopUpload('));
  assert.ok(!reset.includes('startUncertain'));
});
