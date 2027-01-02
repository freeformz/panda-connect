// Optional browser regression test for the SD card page's responsive layout and its review safety. It drives the built
// UI in headless Chrome or Chromium, with a throwaway profile, against the synthetic host in layout-fixture.js. Only
// static files are served, on loopback. There are no dependencies beyond the UI's own.
//
//   npm --prefix ui ci && npm --prefix ui run build && node scripts/test-layout.mjs
//
// Set CHROME to the browser executable if none is on PATH.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { existsSync, mkdtempSync, rmSync } from 'node:fs';
import { readFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';

const repo = new URL('../', import.meta.url);
const names = ['chromium', 'chromium-browser', 'google-chrome', 'google-chrome-stable', 'chrome'];
const browser = process.env.CHROME || (process.env.PATH ?? '').split(delimiter)
  .flatMap(folder => names.map(name => join(folder, name))).find(path => existsSync(path));
assert(browser, 'Chrome or Chromium not found: put one on PATH or set CHROME');
assert(existsSync(new URL('ui/dist/ui/index.js', repo)), 'ui/dist is missing: build the UI first');

const svelte = '/node/svelte/src';
const imports = {
  svelte: `${svelte}/index-client.js`, 'svelte/internal/client': `${svelte}/internal/client/index.js`,
  'svelte/internal/disclose-version': `${svelte}/internal/disclose-version.js`,
  '#client/constants': `${svelte}/internal/client/constants.js`, clsx: '/node/clsx/dist/clsx.mjs',
  'esm-env': '/node/esm-env/index.js', 'esm-env/browser': '/node/esm-env/true.js',
  'esm-env/development': '/node/esm-env/false.js', 'esm-env/node': '/node/esm-env/false.js',
};
const document = `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<link rel="icon" href="data:,"><style>body{margin:0;font-family:sans-serif}</style>
<script type="importmap">${JSON.stringify({ imports })}</script><main></main>
<script type="module" src="/layout-fixture.js"></script>`;
const policy = "default-src 'none'; script-src 'self' 'unsafe-inline'; connect-src 'self'; style-src 'unsafe-inline'; "
  + 'img-src blob: data:';
const served = /^\/(?:ui|node\/(?:svelte\/src|clsx\/dist|esm-env))\/(?:[\w-]+\/)*[\w.-]+\.(?:js|mjs|json)$/;
const refused = [];
const server = createServer(async (request, response) => {
  const { pathname } = new URL(request.url, 'http://127.0.0.1');
  try {
    assert.equal(request.method, 'GET');
    let body = document;
    if (pathname === '/layout-fixture.js') body = await readFile(new URL('scripts/layout-fixture.js', repo));
    else if (pathname !== '/') {
      assert.match(pathname, served);
      const file = pathname.startsWith('/ui/') ? `ui/dist${pathname}` : `ui/node_modules/${pathname.slice(6)}`;
      body = await readFile(new URL(file, repo));
    }
    const type = pathname === '/' ? 'text/html' : pathname.endsWith('.json') ? 'application/json' : 'text/javascript';
    response.writeHead(200, { 'Content-Type': type, 'Content-Security-Policy': policy }).end(body);
  } catch {
    refused.push(`${request.method} ${pathname}`);
    response.writeHead(404).end();
  }
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));

// A minimal DevTools protocol client over Chrome's debugging pipe.
const profile = mkdtempSync(join(tmpdir(), 'panda-layout-'));
const chrome = spawn(browser, ['--headless=new', `--user-data-dir=${profile}`, '--remote-debugging-pipe',
  '--no-first-run', '--no-default-browser-check', '--disable-extensions', '--disable-background-networking',
  '--disable-component-update', '--disable-sync', '--no-proxy-server', '--use-mock-keychain', '--password-store=basic',
  '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1',
], { stdio: ['ignore', 'ignore', 'ignore', 'pipe', 'pipe'] });
const pending = new Map();
const errors = [];
let sequence = 0;
let sessionId;
let buffer = '';
let stopped;
const exited = new Promise(resolve => {
  const end = reason => {
    stopped = new Error(`browser stopped: ${reason}`);
    for (const { reject } of pending.values()) reject(stopped);
    resolve();
  };
  chrome.on('error', error => end(error.message));
  chrome.on('exit', (code, signal) => end(signal ?? code));
});
const watchdog = setTimeout(() => chrome.kill('SIGKILL'), 150_000);
for (const pipe of [chrome.stdio[3], chrome.stdio[4]]) pipe.on('error', () => {});
chrome.stdio[4].setEncoding('utf8').on('data', data => {
  const messages = (buffer + data).split('\0');
  buffer = messages.pop();
  for (const { id, result, error, method, params } of messages.map(message => JSON.parse(message))) {
    if (method === 'Runtime.exceptionThrown') {
      errors.push(params.exceptionDetails.exception?.description ?? params.exceptionDetails.text);
    }
    if (method === 'Log.entryAdded' && params.entry.level === 'error') errors.push(params.entry.text);
    if (error) pending.get(id)?.reject(new Error(error.message));
    else pending.get(id)?.resolve(result);
    pending.delete(id);
  }
});
const send = (method, params) => new Promise((resolve, reject) => {
  if (stopped) return reject(stopped);
  pending.set(++sequence, { resolve, reject });
  chrome.stdio[3].write(`${JSON.stringify({ id: sequence, method, params, sessionId })}\0`);
});

async function evaluate(expression) {
  const { result, exceptionDetails } = await send('Runtime.evaluate', { expression, returnByValue: true });
  if (exceptionDetails) throw new Error(`${exceptionDetails.exception?.description} in ${expression}`);
  return result.value;
}
async function wait(expression, attempts = 100) {
  for (let attempt = 0; attempt < attempts; attempt++) {
    if (await evaluate(expression)) return;
    await sleep(50);
  }
  assert.fail(`timed out waiting for ${expression}`);
}
const el = selector => `fixture.all('${selector}')[0]`;
const count = selector => evaluate(`fixture.all('${selector}').length`);
const appear = selector => wait(`!!${el(selector)}`);
const gone = async (...selectors) => {
  for (const selector of selectors) assert.equal(await count(selector), 0, `${selector} must not be shown`);
};
// A real pointer click, so that hidden, disabled or covered targets fail.
async function click(target) {
  await wait(`!!(${target}) && !(${target}).disabled`);
  const at = await evaluate(`fixture.point(${target})`);
  assert(at, `not clickable: ${target}`);
  for (const type of ['mousePressed', 'mouseReleased']) {
    await send('Input.dispatchMouseEvent', { type, ...at, button: 'left', clickCount: 1 });
  }
  await sleep(100);
}
async function press(key, code, windowsVirtualKeyCode, text) {
  await send('Input.dispatchKeyEvent', { type: 'keyDown', key, code, windowsVirtualKeyCode, text });
  await send('Input.dispatchKeyEvent', { type: 'keyUp', key, code, windowsVirtualKeyCode });
  await sleep(100);
}
async function resize(width) {
  await send('Emulation.setDeviceMetricsOverride', { width, height: 850, deviceScaleFactor: 1, mobile: false });
  await sleep(150);
}
async function open(query, width) {
  await resize(width);
  await send('Page.navigate', { url: `http://127.0.0.1:${server.address().port}/?${query}` });
  await wait(`location.search === '${query && `?${query}`}' && !!window.fixture && !!fixture.row(0)`
    + ' && fixture.row(0).checkVisibility()');
  await sleep(300);
}
const fits = async () => assert.equal(await evaluate('fixture.overflow()'), 0, 'horizontal overflow');
const holds = async (expression, message) => assert(await evaluate(expression), message);
// Archive reads and POSTs happen only when asked for; live video, commands and uploads never do here.
async function traffic(previews, reviews, starts = 0) {
  const seen = await evaluate(`['getDeviceFileThumbnail', 'pandaDispatchReview', 'pandaDispatchStart', 'cameraLive',
    'unexpected'].map(name => fixture.calls.filter(call => call === name).length)`);
  assert.deepEqual(seen, [previews, reviews, starts, 0, 0], 'previews, reviews, starts, live video, unexpected calls');
}

const list = '[role=radiogroup]';
const back = '[data-change-file]';
const preview = '[data-preview-only]';
const review = '[data-dispatch-review]';
const panel = '[data-dispatch-review-panel]';
const thumbnail = '[data-review-thumbnail]';
const cancel = '[data-dispatch-cancel]';
const start = '[data-dispatch-start]';
const bed = '[data-dispatch-bed]';
const source = '[data-dispatch-source]';
const picture = 'img:not([data-job-thumbnail])';
const current = '[data-stage-current]';
const history = '[data-stage-history]';
const seen = '[data-stage-seen]';
const plate = '[data-sliced-plate]';

const textOf = selector => `${el(selector)}?.innerText.replace(/\\s+/g, ' ').trim()`;
const reads = (selector, text) => wait(`${textOf(selector)}?.includes(${JSON.stringify(text)})`, 200);
// The open history is one list in reading order, wrapping like text, with an arrow leading each item but the first.
async function trail(names) {
  const { flow, left, right, items } = await evaluate(`(() => {
    const list = ${el(history)}.querySelector('ol');
    const style = getComputedStyle(list);
    const { left, right } = list.getBoundingClientRect();
    return { left, right, flow: [list.tagName, style.display, style.flexWrap, style.columnCount, style.columnWidth],
      items: [...list.children].map(item => {
        const { left, right, top, bottom } = item.getBoundingClientRect();
        const first = document.createRange();
        first.setStart(item.firstChild, 0);
        first.setEnd(item.firstChild, 1);
        const letter = first.getBoundingClientRect();
        return { tag: item.tagName, code: item.dataset.code, text: item.textContent, left, right, top, bottom,
          arrow: getComputedStyle(item, '::before').content, indent: letter.left - left, drop: letter.top - top };
      }) };
  })()`);
  assert.deepEqual(flow, ['OL', 'flex', 'wrap', 'auto', 'auto']);
  assert.deepEqual(items.map(item => item.text), names);
  assert.deepEqual(items.map(item => item.code), names.map(name => name.match(/\d+(?=\)?$)/)[0]));
  items.forEach((item, i) => {
    assert.equal(item.tag, 'LI');
    assert(item.left >= left - 1 && item.right <= right + 1, `${item.text} leaves the list`);
    // The arrow shares the first line with the item's first letter, so it is never left at the end of a line.
    assert(item.drop < 8, `${item.text}: arrow on a line of its own`);
    if (!i) {
      assert.equal(item.arrow, 'none');
      assert(item.indent < 1, 'nothing leads the first item');
      return;
    }
    assert.match(item.arrow, /→/);
    assert(item.indent > 8, `${item.text}: no room for its arrow`);
    const before = items[i - 1];
    assert(item.top >= before.bottom - 1 || (Math.abs(item.top - before.top) < 1 && item.left >= before.right),
      `${item.text} must follow ${before.text}`);
  });
  return new Set(items.map(item => Math.round(item.top))).size;
}
async function startReview() {
  await click(el(review));
  await appear(panel);
  // A new review is never armed, whatever was chosen before.
  await holds(`!${el(bed)}.checked && ${el(source)}.value === '' && ${el(start)}.disabled`,
    'review must start unarmed');
}
const choose = label => evaluate(`${el(source)}.value = '${label}';
  ${el(source)}.dispatchEvent(new Event('change', { bubbles: true }))`);
// Sources first: the plate confirmation belongs to the choices shown when it was ticked.
async function arm() {
  await choose('A1');
  await click(el(bed));
  await wait(`!${el(start)}.disabled`);
}
const unconfirmed = async () => {
  await sleep(100);
  await holds(`!${el(bed)}.checked && ${el(start)}.disabled`, 'changing a source must clear the plate confirmation');
};

try {
  const { targetId } = await send('Target.createTarget', { url: 'about:blank' });
  ({ sessionId } = await send('Target.attachToTarget', { targetId, flatten: true }));
  for (const domain of ['Page', 'Runtime', 'Log']) await send(`${domain}.enable`);

  // Wide: list beside the selected file, nothing read until asked, one picture at a time.
  await open('', 1280);
  await appear(review);
  await appear(preview);
  const leftmost = `Math.min(fixture.box('${review}').left, fixture.box('${preview}').left)`;
  await holds(`fixture.box('${list}').right <= ${leftmost}`, 'wide: the list belongs left of the selected file');
  await gone(picture, back, panel, '[data-action]');
  await fits();
  await click(el('[data-camera-toggle]')); // Shows the camera panel; live video still waits for Play.
  await traffic(0, 0);
  assert.equal(await count('input[type=file]'), 1, 'the upload picker stays visible');
  await evaluate(`{ const input = ${el('input[type=file]')}; const data = new DataTransfer();
    data.items.add(new File(['synthetic'], 'Synthetic_upload.gcode.3mf')); input.files = data.files;
    input.dispatchEvent(new Event('change', { bubbles: true })); }`);
  await wait(`document.body.innerText.includes('Synthetic_upload.gcode.3mf')`);

  await click(el(preview));
  await appear(picture);
  assert.equal(await count(picture), 1);
  await traffic(1, 0);
  await startReview();
  await appear(thumbnail);
  assert.equal(await count(picture), 1, 'the reviewed picture replaces the preview');
  await reads(plate, 'Textured PEI plate');
  await click(el(bed)); // Ticked too early, then invalidated by choosing a source.
  await choose('A1');
  await unconfirmed();
  await arm();
  await choose('A2'); // Changing an already chosen source invalidates it too.
  await unconfirmed();
  await click(el(bed));
  await wait(`!${el(start)}.disabled`);
  await click(el(cancel));
  await gone(panel, thumbnail);
  await startReview();
  await arm();
  await click('fixture.row(2)');
  await gone(panel, picture);
  await traffic(1, 2);
  await click('fixture.row(0)');
  await gone(panel);
  await startReview();
  await arm();
  await click(`fixture.button('refresh')`);
  await appear(review);
  await gone(panel);
  await startReview();
  await arm();
  await resize(390);
  await resize(1280);
  await traffic(1, 4);

  // Narrow (in German, for longer labels): the list first, then the file, with the keyboard too.
  await open('lang=de', 390);
  await gone(preview, review, back);
  await fits();
  await evaluate(`fixture.row(0).querySelector('input').focus()`);
  await press('Enter', 'Enter', 13, '\r'); // Opens the already selected file.
  await appear(back);
  await appear(preview);
  await gone(list);
  await wait('document.activeElement !== document.body && document.activeElement.checkVisibility()');
  await evaluate(`${el(back)}.focus()`);
  await press('Enter', 'Enter', 13, '\r');
  await appear(list);
  await wait(`document.activeElement.checkVisibility()
    && !!document.activeElement.closest('${list}, input[type=search]')`);
  await gone(preview, review, back);
  await click('fixture.row(1)');
  await appear(back);
  await fits();
  await traffic(0, 0);
  await startReview();
  await arm();
  await reads(plate, 'Strukturierte PEI-Platte');
  await fits();
  for (const selector of [back, cancel, start]) {
    await holds(`fixture.box('${selector}').left >= 0 && fixture.box('${selector}').right <= innerWidth`,
      `${selector} must fit the phone`);
  }
  await click(el(back));
  await gone(panel, thumbnail);
  await resize(1280);
  await gone(panel);
  await resize(390);
  await click('fixture.row(1)');
  await gone(panel);
  await traffic(0, 1);

  // A start in flight, then its uncertain outcome, survives everything the page lets the user try. That includes a
  // preview requested before the review and failing only once the start is on its way.
  await evaluate('fixture.holdPreview = true');
  await click(el(preview));
  await wait('!!fixture.failPreview');
  await startReview();
  await arm();
  await click(el(start));
  await wait('!!fixture.release');
  const held = async action => {
    await sleep(150);
    await holds(`fixture.says('dispatchStarting')`, `the start in flight was hidden by ${action}`);
  };
  await held('starting');
  await evaluate('fixture.failPreview()');
  await held('a late preview failure');
  await evaluate(`${el(back)}?.click()`);
  await held('going back');
  await resize(1280);
  await held('widening');
  await evaluate(`{ const search = document.querySelector('input[type=search]'); search.value = 'bracket';
    search.dispatchEvent(new Event('input', { bubbles: true })); }`);
  await held('filtering');
  await evaluate('fixture.row(2)?.click()');
  await held('changing file');
  await evaluate(`fixture.button('refresh')?.click()`);
  await held('refreshing');
  await resize(390);
  await held('narrowing');
  await evaluate('fixture.release()');
  await wait(`fixture.says('dispatchUncertain')`);
  await gone(start);
  const uncertain = async action => {
    await sleep(300);
    await holds(`fixture.says('dispatchUncertain')`, `the uncertain outcome was hidden by ${action}`);
    await fits();
  };
  await click(el(back));
  await appear(list);
  await uncertain('going back');
  await click('fixture.row(2)');
  await appear(back);
  await uncertain('changing file');
  await gone(start);
  await traffic(1, 2, 1);
  // Previewing that other file fails afterwards: its error must not take the uncertain outcome with it.
  await evaluate('delete fixture.failPreview');
  await click(el(preview));
  await wait('!!fixture.failPreview');
  await evaluate('fixture.failPreview()');
  await uncertain('a later preview failure');
  await gone(start);
  await traffic(2, 2, 1);

  // An active job and its guarded controls come before the files.
  await open('state=printing', 1280);
  await appear('[data-job-thumbnail]');
  await appear('[data-action=pause]');
  await holds(`['[data-action=pause]', '[data-job-thumbnail]']
    .every(selector => fixture.box(selector).bottom <= fixture.box('${list}').top)`, 'active job above the files');
  await click(el('[data-action=pause]'));
  await appear('[data-action=confirm]');
  await click(el('[data-action=cancel]'));
  await gone('[data-action=confirm]', review);
  await traffic(0, 0);

  // Stages: the current one, the key ones, and the transitions behind a closed disclosure. They follow the watch.
  await open('state=printing&lang=de', 390);
  await reads(current, 'Bettoberfläche wird gescannt (9)');
  await reads(seen, 'Vibrationskompensation (3), Druckplattentyp wird erkannt (11), Bettoberfläche wird gescannt (9)');
  await holds(`!${el(history)}.open`, 'the history starts closed');
  await click(`${el(history)}.querySelector('summary')`);
  for (const label of ['Warten auf Heizbetttemperatur (54)', 'Drucken (0)', 'Phase 78']) await reads(history, label);
  await fits();
  // Each newer stage, up to the longest names, follows on the narrowest phone without widening it.
  await resize(320);
  for (const [code, label] of [[54, 'Warten auf Heizbetttemperatur (54)'], [0, 'Drucken (0)'], [78, 'Phase 78'],
    [28, 'Pause: Problem mit der Druckraumtemperaturregelung (28)'],
    [75, 'Heizbettunterseite wird auf Fremdkörper geprüft (75)'], [10, 'Erste Schicht wird geprüft (10)']]) {
    await evaluate(`fixture.setStage(${code})`);
    await reads(current, label);
    await holds(`${el(current)}.dataset.code === '${code}'`, 'the current stage keeps its code');
    await fits();
  }
  await holds(`!document.body.innerText.includes('stage_')`, 'no raw message keys');
  await resize(390);
  await holds(`${el(history)}.open`, 'a newer read must not close the history');
  await evaluate('fixture.setStage(null)');
  await reads(current, 'Unbekannt');
  // A returning tab shows nothing from before it was hidden, until the watch has read again.
  const stageless = `!${el(current)} && !${el(history)} && !${el(seen)}`;
  await evaluate('fixture.setHidden(true)');
  await holds(stageless, 'a hidden page must drop its stages');
  await evaluate('fixture.setHidden(false)');
  await holds(stageless, 'a returning page must wait for a new read');
  await wait(`!!${el(current)}`, 200);
  // Neither does a read requested before the page was hidden, however late it answers.
  await evaluate('fixture.holdReads = true');
  await wait('!!fixture.releaseRead', 200);
  await evaluate('fixture.setHidden(true); fixture.setHidden(false); fixture.holdReads = false; fixture.releaseRead()');
  await sleep(300);
  await holds(stageless, 'an earlier read must not bring stages back');
  await wait(`!!${el(current)}`, 200);
  await evaluate('fixture.failReads = true');
  await wait(`!${el(current)} && !${el(history)} && !${el(seen)}`, 200);
  await evaluate('fixture.failReads = false');
  await appear(current);
  await evaluate('fixture.setFinished()');
  await wait(`!${el(current)}`, 200);
  await appear(history);
  await holds(`!!${el(history)}.closest('.job.last')`, 'an ended job belongs to the last print');
  await evaluate('fixture.setPrinting(false)');
  await wait(`!${el(history)} && !${el(seen)}`, 200);
  await traffic(0, 0);

  // A finished job keeps everything behind its disclosure, with or without a picture.
  for (const [query, pictures] of [['state=finished', 1], ['state=finished&thumbnail=none', 0]]) {
    await open(query, 390);
    await appear(history);
    await sleep(300);
    assert.equal(await count('[data-job-thumbnail]'), pictures);
    await gone(current, seen, '[data-action]');
    await click(`${el(history)}.querySelector('summary')`);
    await reads(seen, 'Vibration compensation (3)');
    for (const label of ['Waiting for bed temperature (54)', 'Printing (0)', 'Stage 78']) await reads(history, label);
    await fits();
    await traffic(0, 0);
  }

  // The history is a compact trail, for a running print and an ended one, in both languages and down to 320px.
  const trails = [
    ['', ['Waiting for bed temperature (54)', 'Cleaning nozzle tip (14)', 'Auto bed leveling (1)']],
    ['&lang=de', ['Warten auf Heizbetttemperatur (54)', 'Düsenspitze wird gereinigt (14)',
      'Automatisches Bett-Leveling (1)']],
  ];
  // Unnamed codes and the longest German names take their place in the same trail.
  const odd = [
    ['', '54,14,1,78', [...trails[0][1], 'Stage 78']],
    ['&lang=de', '28,75,78', ['Pause: Problem mit der Druckraumtemperaturregelung (28)',
      'Heizbettunterseite wird auf Fremdkörper geprüft (75)', 'Phase 78']],
  ];
  for (const state of ['printing', 'finished']) {
    for (const [lang, codes, names] of [...trails.map(([lang, names]) => [lang, '54,14,1', names]), ...odd]) {
      await open(`state=${state}&trail=${codes}${lang}`, 1280);
      await appear(history);
      await holds(`!!${el(history)}.closest('.job.${state === 'printing' ? 'active' : 'last'}')`, `${state} print`);
      await click(`${el(history)}.querySelector('summary')`);
      const wide = await trail(names);
      if (codes === '54,14,1') assert.equal(wide, 1, 'three stages share one wide line');
      await resize(320);
      assert(await trail(names) > 1, 'a narrow trail wraps');
      await fits();
      await traffic(0, 0);
    }
  }

  // A print starting elsewhere retires an armed review. Device reads are a few seconds apart.
  await open('', 1280);
  await appear(review);
  await startReview();
  await arm();
  await evaluate('fixture.setPrinting(true)');
  await wait(`!${el(review)} && !${el(panel)} && !${el(start)}`, 200);
  await traffic(0, 1);

  // Controls for a print that has ended go away, an open confirmation included.
  await open('state=printing', 1280);
  await click(el('[data-action=pause]'));
  await appear('[data-action=confirm]');
  await evaluate('fixture.setPrinting(false)');
  await wait(`!${el('[data-action]')}`, 200);
  await traffic(0, 0);

  // Alerts stay above both phone views; only the blocking one removes print review.
  for (const [hms, alert, reviewable] of [['lens', '[data-hms-lens]', 1], ['fault', '[data-hms-blocking]', 0]]) {
    await open(`hms=${hms}`, 390);
    await holds(`fixture.box('${alert}').bottom <= fixture.box('${list}').top`, `${alert} above the list`);
    await click('fixture.row(0)');
    await appear(preview);
    await sleep(300);
    await holds(`fixture.box('${alert}').bottom <= fixture.box('${preview}').top`, `${alert} above the file`);
    assert.equal(await count(review), reviewable, `${hms}: print review availability`);
    await fits();
    await traffic(0, 0);
  }

  assert.deepEqual(errors, [], 'page errors');
  assert.deepEqual(refused, [], 'requests outside the static files');
  console.log('layout test passed');
} catch (error) {
  if (errors.length || refused.length) console.error({ errors, refused });
  throw error;
} finally {
  clearTimeout(watchdog);
  chrome.kill();
  await exited;
  server.closeAllConnections();
  server.close();
  rmSync(profile, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
}
