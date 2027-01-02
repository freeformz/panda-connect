// The Jobs plate store against a synthetic host: no DOM, network or printer. All identifiers are made up.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { setTimeout as sleep } from 'node:timers/promises';
import { compile } from 'svelte/compiler';
import { createPlates } from './plates.js';

const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=';
// The same picture with a different, still accepted, trailing checksum.
const otherPNG = Buffer.from(Buffer.from(png, 'base64').map((byte, i, all) => i === all.length - 1 ? byte ^ 1 : byte))
  .toString('base64');
// Include a letter so the uppercase rejection cases actually change the ID.
const job = n => `0189ab00-0000-7000-8000-${String(n).padStart(12, '0')}`;
const plate = (n, thumbnail_png = png) => ({ job_id: job(n), thumbnail_png });
const json = (body, status = 200, headers = { 'Content-Type': 'application/json' }) =>
  new Response(typeof body === 'string' ? body : JSON.stringify(body), { status, headers });

const created = new Set();
const { createObjectURL, revokeObjectURL } = URL;
URL.createObjectURL = blob => {
  const url = createObjectURL.call(URL, blob);
  created.add(url);
  return url;
};
URL.revokeObjectURL = url => {
  assert.ok(created.delete(url), 'revoked once');
  revokeObjectURL.call(URL, url);
};

function setup(t, options = {}) {
  const page = Object.assign(new EventTarget(), { hidden: false });
  const controller = new AbortController();
  const calls = [];
  const fixture = { page, controller, calls, answer: () => json({ plates: [plate(1), plate(2)] }) };
  const host = {
    namespace: 'test.synthetic.panda', signal: controller.signal,
    client: { transport: { async call(operation, request, signal) {
      calls.push({ operation, request, signal });
      return fixture.answer(calls.length);
    } } },
  };
  fixture.plates = createPlates(host, { interval: 60, gap: 20, deadline: 40, page, ...options });
  fixture.watch = n => {
    const seen = { url: undefined, history: [] };
    seen.stop = fixture.plates.watch(typeof n === 'number' ? job(n) : n, url => {
      seen.url = url;
      seen.history.push(url);
    });
    return seen;
  };
  fixture.setHidden = hidden => {
    page.hidden = hidden;
    page.dispatchEvent(new Event('visibilitychange'));
  };
  t.after(async () => {
    controller.abort();
    await sleep(0);
    assert.deepEqual([...created], [], 'every blob URL is revoked');
  });
  return fixture;
}
async function until(condition) {
  for (let i = 0; i < 200; i++) {
    if (condition()) return;
    await sleep(5);
  }
  assert.fail(`timed out: ${condition}`);
}

test('one batched GET with the exact contract, shared by every cell and section', async t => {
  const f = setup(t, { interval: 10_000 });
  const cells = [f.watch(1), f.watch(1), f.watch(2), f.watch(3)];
  assert.equal(f.calls.length, 0, 'the read is coalesced');
  await until(() => cells[0].url);
  assert.equal(f.calls.length, 1);
  const { operation, request, signal } = f.calls[0];
  assert.deepEqual(operation, { id: 'pandaJobPlates', method: 'get', path: '/api/v1/modules/{namespace}/jobs/plates',
    response: 'raw', anonymous: false });
  assert.deepEqual(request, { path: { namespace: 'test.synthetic.panda' },
    header: { Accept: 'application/json', 'Cache-Control': 'no-cache, no-store' } });
  assert.ok(signal instanceof AbortSignal);
  assert.match(cells[0].url, /^blob:/);
  assert.equal(cells[1].url, cells[0].url, 'one URL per job');
  assert.notEqual(cells[2].url, cells[0].url);
  assert.equal(cells[3].url, '', 'a miss draws nothing');
  const section = f.watch(1);
  assert.equal(section.url, cells[0].url, 'a later surface uses the shared answer');
  await sleep(40);
  assert.equal(f.calls.length, 1);
});

test('only canonical UUIDv7 job IDs are looked up', async t => {
  const f = setup(t);
  for (const id of ['', undefined, 'task:1', job(1).toUpperCase(), `${job(1)} `,
    '01890000-0000-4000-8000-000000000001', '01890000-0000-7000-c000-000000000001']) {
    const seen = { url: 'unset' };
    f.plates.watch(id, url => { seen.url = url; })();
    assert.equal(seen.url, '');
  }
  await sleep(40);
  assert.equal(f.calls.length, 0);
});

test('any doubtful answer clears every picture', async t => {
  const big = { plates: [plate(1)], pad: 'x'.repeat(800 << 10) };
  const answers = [
    () => json({ plates: [plate(1), plate(1)] }),
    () => json({ plates: [plate(1), { job_id: job(2).toUpperCase(), thumbnail_png: png }] }),
    () => json({ plates: [plate(1), { job_id: '01890000-0000-4000-8000-000000000002', thumbnail_png: png }] }),
    () => json({ plates: [plate(1), plate(2, 'AAAA')] }),
    () => json({ plates: [plate(1), { ...plate(2), file_id: 'private' }] }),
    () => json({ plates: [plate(1)], printer_id: 'private' }),
    () => json({ plates: Array.from({ length: 9 }, (_, i) => plate(i + 1)) }),
    () => json({ plates: null }),
    () => json([plate(1)]),
    () => json('{"plates":['),
    () => json(big),
    () => json({ plates: [plate(1)] }, 200, { 'Content-Type': 'text/html' }),
    () => json({ plates: [plate(1)] }, 401),
    () => json({ plates: [plate(1)] }, 403),
    () => json({ plates: [plate(1)] }, 503),
    () => { throw Object.assign(new Error('denied'), { status: 403 }); },
    () => ({ plates: [plate(1)] }),
  ];
  for (const [i, answer] of answers.entries()) {
    const f = setup(t, { interval: 30 });
    try {
      const cell = f.watch(1);
      await until(() => cell.url);
      f.answer = answer;
      await until(() => cell.url === '');
      assert.equal(created.size, 0, `answer ${i}`);
    } finally {
      // Never leave a polling timer running if an assertion fails early in the loop.
      f.controller.abort();
    }
  }
});

test('eight distinct plates are accepted', async t => {
  const f = setup(t);
  f.answer = () => json({ plates: Array.from({ length: 8 }, (_, i) => plate(i + 1)) });
  const cells = [1, 8].map(n => f.watch(n));
  await until(() => cells.every(cell => cell.url));
});

test('revalidation keeps an unchanged picture, replaces a changed one and drops a removed one', async t => {
  const f = setup(t);
  const cell = f.watch(1);
  await until(() => cell.url);
  const first = cell.url;
  await until(() => f.calls.length >= 3);
  assert.deepEqual(new Set(cell.history.filter(Boolean)), new Set([first]));
  f.answer = () => json({ plates: [plate(1, otherPNG)] });
  await until(() => cell.url && cell.url !== first);
  assert.equal(created.has(first), false);
  f.answer = () => json({ plates: [] });
  await until(() => cell.url === '');
  assert.equal(created.size, 0);
});

test('a job listed before its start is confirmed gets its picture later', async t => {
  const f = setup(t);
  f.answer = () => json({ plates: [] });
  const cell = f.watch(1);
  await until(() => f.calls.length === 1);
  await sleep(10);
  assert.equal(cell.url, '');
  f.answer = () => json({ plates: [plate(1)] });
  await until(() => cell.url);
});

test('newly listed jobs are looked up early, without a storm', async t => {
  const f = setup(t, { interval: 10_000, gap: 60 });
  f.answer = () => json({ plates: [] });
  f.watch(1);
  await until(() => f.calls.length === 1);
  await sleep(10);
  for (let n = 2; n < 30; n++) f.watch(n);
  assert.equal(f.calls.length, 1, 'starts are spaced');
  await until(() => f.calls.length === 2);
  await sleep(90);
  assert.equal(f.calls.length, 2, 'then only the periodic revalidation');
});

test('a job that appears during a read is looked up once more', async t => {
  const f = setup(t, { interval: 10_000 });
  let release;
  f.answer = () => new Promise(resolve => { release = resolve; });
  f.watch(1);
  await until(() => release);
  const late = f.watch(2);
  f.answer = () => json({ plates: [plate(2)] });
  release(json({ plates: [] }));
  await until(() => late.url);
  assert.equal(f.calls.length, 2);
});

test('failing reads are not hastened by new cells', async t => {
  const f = setup(t, { interval: 10_000 });
  f.answer = () => json({}, 503);
  f.watch(1);
  await until(() => f.calls.length === 1);
  await sleep(30);
  f.watch(2);
  await sleep(60);
  assert.equal(f.calls.length, 1);
});

test('a changing cell keeps the shared data; the last one to leave drops it and stops reading', async t => {
  const f = setup(t);
  const first = f.watch(1);
  await until(() => first.url);
  first.stop();
  const next = f.watch(2);
  assert.match(next.url, /^blob:/, 'no second read within one update');
  assert.equal(f.calls.length, 1);
  next.stop();
  await sleep(100);
  assert.equal(created.size, 0);
  assert.equal(f.calls.length, 1);
  const again = f.watch(1);
  assert.equal(again.url, '', 'nothing from before');
  await until(() => again.url);
});

test('a hidden page drops its pictures and reads nothing until it returns', async t => {
  const f = setup(t);
  const cell = f.watch(1);
  await until(() => cell.url);
  f.setHidden(true);
  assert.equal(cell.url, '');
  assert.equal(created.size, 0);
  const count = f.calls.length;
  const other = f.watch(2);
  await sleep(100);
  assert.equal(f.calls.length, count);
  assert.equal(other.url, '');
  f.setHidden(false);
  assert.equal(cell.url, '', 'a fresh read first');
  await until(() => cell.url && other.url);
});

for (const [how, cancel] of [['hiding', f => f.setHidden(true)], ['teardown', (f, cell) => cell.stop()],
  ['host abort', f => f.controller.abort()]]) {
  test(`${how} aborts the request in flight and ignores its late answer`, async t => {
    const f = setup(t, { deadline: 10_000 });
    let release;
    f.answer = () => new Promise(resolve => { release = resolve; });
    const cell = f.watch(1);
    await until(() => release);
    cancel(f, cell);
    await sleep(0);
    assert.equal(f.calls[0].signal.aborted, true);
    release(json({ plates: [plate(1)] }));
    await sleep(40);
    assert.equal(cell.url, '');
    assert.equal(created.size, 0);
    assert.equal(f.calls.length, 1);
  });
}

test('a hung read is cut off and clears; host abort ends everything', async t => {
  const f = setup(t, { interval: 30 });
  const cell = f.watch(1);
  await until(() => cell.url);
  f.answer = () => new Promise(() => {});
  await until(() => cell.url === '');
  f.answer = () => json({ plates: [plate(1)] });
  await until(() => cell.url);
  f.controller.abort();
  assert.equal(cell.url, '');
  const count = f.calls.length;
  assert.equal(f.watch(2).url, '');
  await sleep(80);
  assert.equal(f.calls.length, count);
});

test('the view is accessible, localized, buttonless and stable for the stock harness', async () => {
  const read = file => readFile(new URL(file, import.meta.url), 'utf8');
  const view = await read('job-plate.svelte');
  assert.deepEqual(compile(view, { generate: 'client', css: 'injected' }).warnings, []);
  for (const part of ['data-panda-plate="column"', 'data-panda-plate="detail"']) assert.ok(view.includes(part), part);
  assert.doesNotMatch(view, /<button|<a\s/);
  const used = [...view.matchAll(/\bt\('([A-Za-z_]+)'/g)].map(match => match[1]);
  assert.ok(used.length);
  for (const lang of ['en', 'de']) {
    const strings = JSON.parse(await read(`locales/${lang}.json`));
    assert.deepEqual(used.filter(key => !strings[key]), []);
  }
  const index = await read('index.js');
  for (const slot of ['jobColumn', 'jobSection']) assert.ok(index.includes(`host.register.${slot}?.('panda-plate'`));
});
