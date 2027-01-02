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

test('stage and plate names exist in both languages and their selectors are stable', () => {
  const stageKeys = [...Array(78).keys()].map(code => `stage_${code}`);
  const keys = [...stageKeys, 'stageUnknown', 'stageOther', ...['cool_plate', 'eng_plate', 'hot_plate',
    'textured_plate', 'supertack_plate', 'textured_cool_plate', '3d_effect_plate'].map(plate => `bedType_${plate}`)];
  for (const strings of locales) {
    assert.deepEqual(keys.filter(key => !strings[key]), []);
    assert.deepEqual(Object.keys(strings).filter(key => /^stage_/.test(key)).sort(), stageKeys.toSorted());
  }
  // Stages 7 and 8 are worded as in OrcaSlicer.
  assert.deepEqual([locales[0].stage_7, locales[0].stage_8], ['Heating nozzle', 'Calibrating dynamic flow']);
  for (const part of ['data-stage-current', 'data-stage-history', 'data-stage-seen']) {
    assert.ok(page.includes(part), part);
  }
  assert.ok(dispatch.includes('data-sliced-plate'));
  // Stage observations only ever reach the display.
  assert.doesNotMatch(dispatch, /observedStages|bambu\/stages/);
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
