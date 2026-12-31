import assert from 'node:assert/strict';
import { setImmediate as settle } from 'node:timers/promises';
import test from 'node:test';
import { compareSlices, inspect, listPrinters, listSlices, loadPreview } from './reader.js';

const id = '12222222-3333-4444-8555-666666666666';
const other = '22222222-3333-4444-8555-666666666666';
const printer = { id, name: 'Bench', connected: true, firmware: '01.12.01.00' };
const device = {
  ...printer, driver: 'studio-driver', kind: 'printer', vendor: 'Bambu Lab', model: 'X1 Carbon',
  actions: ['observe', 'operate'], capabilities: ['core.command.send_info', 'core.command.send_file_info'],
};
const card = { mountpoint: '/sdcard', name: 'sdcard', read_only: true, type: 'Bambu local storage', free_space: null };
const storage = { reported: true, items: [card] };
const directory = { name: 'sdcard', path: 'sdcard', folder: true, read_only: true, size: 0 };
const suffix = '.GCODE.3mF';
const name = 'a + #&= 🐼 '.padEnd(245 - 3, 'x') + suffix; // 255 UTF-8 bytes.
const file = { printerId: id, name, path: `sdcard/${name}`, size: 65091, modified: '2025-01-01T00:00:00Z' };
const row = { name, path: file.path, size: file.size, modified: file.modified, folder: false, read_only: true };
const root = { directory, items: [row] };
const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=', 'base64');
const image = (data = png, headers = {}) => new Response(data, {
  headers: { 'Content-Type': 'image/png', ETag: '"65091-1735689600"', ...headers },
});

// Model the beta.4 generated session client, including a raw Response only for the thumbnail operation.
function setup(overrides = {}) {
  const calls = [];
  const session = new AbortController();
  const client = {};
  const answers = {
    listDevices: { items: [device], offset: 0, total: 1, limit: 100 },
    getDevice: device, listDeviceStorages: storage, listDeviceFiles: root, getDeviceFileThumbnail: () => image(),
    ...overrides,
  };
  for (const [method, answer] of Object.entries(answers)) {
    client[method] = async (request, signal) => {
      calls.push({ method, ...request });
      assert.ok(signal instanceof AbortSignal && !signal.aborted);
      return typeof answer === 'function' ? answer(request, signal) : answer;
    };
  }
  const host = { self: 'driver:studio-driver', client, signal: session.signal };
  const controller = new AbortController();
  const { signal } = controller;
  return {
    host, calls, session, controller, signal,
    list: () => listSlices(host, printer, signal),
    inspect: () => inspect(host, printer, signal),
    preview: (selection = file) => loadPreview(host, printer, selection, signal),
  };
}

function refused(code, status = 409, detail = 'sensitive') {
  return () => { throw Object.assign(new Error(detail), { status, code, body: { status, code, detail } }); };
}

function rejects(promise, code) {
  return assert.rejects(promise, { name: 'Error', code, message: code });
}

test('sorts by name, size or date with natural ties and undated files last for both date directions', () => {
  const files = [
    { name: 'job 10.gcode.3mf', size: 30, modified: '2025-01-01T00:00:00Z' },
    { name: 'job 2.gcode.3mf', size: 10, modified: '2025-01-02T00:00:00Z' },
    { name: 'job 1.gcode.3mf', size: 20, modified: '2025-01-02T00:00:00Z' },
    { name: 'undated.gcode.3mf', size: 40 },
  ];
  const order = key => [...files].sort((a, b) => compareSlices(a, b, key)).map(f => files.indexOf(f));
  assert.deepEqual(order('dateDesc'), [2, 1, 0, 3]);
  assert.deepEqual(order('dateAsc'), [0, 2, 1, 3]);
  assert.deepEqual(order('nameAsc'), [2, 1, 0, 3]);
  assert.deepEqual(order('nameDesc'), [3, 0, 1, 2]);
  assert.deepEqual(order('sizeAsc'), [1, 2, 0, 3]);
  assert.deepEqual(order('sizeDesc'), [3, 0, 2, 1]);
});

test('enumerates authorized pages independently of the fleet store, matches this installed driver only', async () => {
  const offline = { ...device, id: other, connected: false, actions: ['observe'] };
  const first = [device, ...[
    { vendor: 'other' }, { model: 'X1' }, { driver: 'panda-connect' }, { id: '../bad' },
    { retired: {} }, { kind: 'camera' }, { connected: 'true' },
  ].map(change => ({ ...device, ...change }))];
  const { calls, host, signal } = setup({
    listDevices: ({ query: { offset } }) => ({ offset, total: first.length + 1, items: offset ? [offline] : first }),
  });
  assert.deepEqual(await listPrinters(host, signal), [printer, { ...printer, id: other, connected: false }]);
  assert.deepEqual(calls.map(c => [c.method, c.query.offset]), [['listDevices', 0], ['listDevices', first.length]]);
  const bad = setup({ listDevices: { offset: 0, total: 9, items: [] } });
  await rejects(listPrinters(bad.host, signal), 'unavailable');
});

test('keeps serials, unit identifiers and device IDs out of labels; fallback still allows reads', async () => {
  const serial = 'X1C-TEST-001';
  for (const name of [`X1 Carbon ${serial}`, `Lab ${serial.toLowerCase()}`, id, 'Local unit:TEST']) {
    const item = { ...device, name, serial, unit_uid: 'unit:TEST' };
    const { host, signal } = setup({ listDevices: { items: [item], offset: 0, total: 1 }, getDevice: item });
    const [entry] = await listPrinters(host, signal);
    assert.deepEqual(entry, { ...printer, name: '' });
    assert.deepEqual(await listSlices(host, entry, signal), [file]);
  }
});

test('rechecks identity, permission, connection, and firmware before storage; never relies on capabilities', async () => {
  for (const [change, code] of [
    [{ actions: ['observe'] }, 'forbidden'], [{ actions: 'operate' }, 'forbidden'], [{ connected: false }, 'offline'],
    [{ id: other }, 'unsupported'], [{ driver: 'other' }, 'unsupported'], [{ firmware: '01.12.01.01' }, 'unsupported'],
  ]) {
    const { list, calls } = setup({ getDevice: { ...device, ...change } });
    await rejects(list(), code);
    assert.equal(calls.length, 1);
  }
  const { host, calls, signal } = setup();
  await rejects(listSlices(host, { ...printer, id: '..' }, signal), 'unsupported');
  assert.equal(calls.length, 0);
});

test('reported absence, unconfirmed or incorrect storage, and a confirmed empty root are different', async () => {
  for (const [reply, code] of [
    [{ reported: true, items: [] }, 'noCard'], [{ reported: false, items: [] }, 'unavailable'],
    [{ reported: false, items: [card] }, 'unavailable'], [{ reported: true }, 'unavailable'],
    [{ reported: true, items: [{ ...card, mountpoint: '/other' }] }, 'unavailable'],
  ]) {
    const { list, calls } = setup({ listDeviceStorages: reply });
    await rejects(list(), code);
    assert.equal(calls.length, 2);
  }
  assert.deepEqual(await setup({ listDeviceFiles: { directory, items: [] } }).list(), []);
});

test('accepts explicit writable storage and directory flags while keeping file rows read-only', async () => {
  for (const mountWritable of [false, true]) {
    for (const directoryWritable of [false, true]) {
      const result = await setup({
        listDeviceStorages: { reported: true, items: [{ ...card, read_only: !mountWritable }] },
        listDeviceFiles: { directory: { ...directory, read_only: !directoryWritable }, items: [row] },
      }).list();
      assert.deepEqual(result, [file]);
    }
  }
});

test('reports writable only when both mount and directory are explicitly writable', async () => {
  for (const mountWritable of [false, true]) {
    for (const directoryWritable of [false, true]) {
      const api = setup({
        listDeviceStorages: { reported: true, items: [{ ...card, read_only: !mountWritable }] },
        listDeviceFiles: { directory: { ...directory, read_only: !directoryWritable }, items: [row] },
      });
      assert.equal((await api.inspect()).writable, mountWritable && directoryWritable);
    }
  }
});

test('requires explicit boolean read_only flags for the mount and directory', async () => {
  for (const change of [{ read_only: undefined }, { read_only: null }, { read_only: 'false' }, { read_only: 0 }]) {
    await rejects(setup({ listDeviceStorages: { reported: true, items: [{ ...card, ...change }] } }).list(), 'unavailable');
    await rejects(setup({ listDeviceFiles: { directory: { ...directory, ...change }, items: [] } }).list(), 'unavailable');
  }
});

test('refresh starts once; ignore held rows until the read lands; no individual file or thumbnail reads', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { list, calls } = setup({
    listDeviceFiles: ({ query }) => query.refresh
      ? { directory, stale: true, reading: true, items: [{ ...row, size: 1 }] } : { ...root, stale: true },
  });
  const result = list();
  await settle();
  t.mock.timers.tick(400);
  assert.deepEqual(await result, [file]);
  assert.deepEqual(calls.map(c => [c.method, c.path.device_id, c.query]), [
    ['getDevice', id, undefined], ['listDeviceStorages', id, { refresh: true }],
    ['listDeviceFiles', id, { path: 'sdcard', refresh: true }], ['listDeviceFiles', id, { path: 'sdcard', refresh: false }],
  ]);
  assert.ok(calls.every(c => c.header['Cache-Control'].includes('no-store')));
});

test('a read that never lands times out rather than accepting stale data or starting a second read', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { preview, calls } = setup({ listDeviceFiles: { ...root, stale: true, reading: true } });
  const result = rejects(preview(), 'timeout');
  for (let i = 0; i < 35; i++) {
    await settle();
    t.mock.timers.tick(400);
  }
  await result;
  assert.equal(calls.filter(c => c.method === 'listDeviceFiles' && c.query.refresh).length, 1);
  assert.equal(calls.at(-1).method, 'listDeviceFiles');
});

test('HTTP problems and faults on 200 responses never expose private details or return old data', async () => {
  for (const [override, code] of [
    [{ listDeviceStorages: refused('core.printer/CAPABILITY_NOT_SUPPORTED') }, 'disabled'],
    [{ listDeviceFiles: refused('core.auth/ACCESS_DENIED', 403) }, 'forbidden'],
    [{ listDeviceFiles: refused('core.printer/SESSION_ENDED') }, 'offline'],
    [{ getDeviceFileThumbnail: refused('core.storage/NO_THUMBNAIL', 404) }, 'noPreview'],
    [{ getDeviceFileThumbnail: refused('core.printer/LISTING_REFUSED', 409, 'path not found on printer') }, 'changed'],
    [{ listDeviceFiles: { ...root, stale: true, fault: { code: 'core.printer/LISTING_UNFINISHED' } } }, 'timeout'],
    [{ listDeviceFiles: { ...root, fault: { code: 'core.printer/LISTING_REFUSED', detail: 'sensitive' } } }, 'unavailable'],
    [{ listDeviceFiles: { ...root, stale: true } }, 'unavailable'],
    [{ getDevice: () => { throw new TypeError('sensitive'); } }, 'unavailable'],
  ]) await rejects(setup(override).preview(), code);
});

test('distinguishes listing limits from the selected archive size limit', async () => {
  const code = 'core.printer/LISTING_REFUSED';
  for (const replies of [
    { listDeviceStorages: refused(code, 409, 'directory listing is too large') },
    { listDeviceFiles: { ...root, fault: { code, detail: 'directory has too many entries' } } },
    { listDeviceFiles: { directory, items: Array(1001).fill(row) } },
  ]) await rejects(setup(replies).preview(), 'listingTooLarge');
});

test('rejects malformed listings rather than presenting a false empty result', async () => {
  const bad = [
    { folder: true }, { read_only: false }, { path: 'sdcard/sub/' + name }, { size: -1 }, { size: '10' },
    { size: Number.MAX_SAFE_INTEGER + 1 }, { modified: '2025-02-31T00:00:00Z' }, { modified: '2025-01-01T00:00:00.123Z' },
  ];
  for (const reply of [
    { directory }, { items: [] }, { ...root, directory: { ...directory, path: 'cache' } },
    { directory, items: [row, row] }, ...bad.map(change => ({ directory, items: [{ ...row, ...change }] })),
  ]) await rejects(setup({ listDeviceFiles: reply }).list(), 'unavailable');
});

test('unsafe direct selections, wrong printer, and ineligible sizes fail before any request', async () => {
  const { preview, calls } = setup();
  for (const prefix of ['.', ' ', '../', 'a/', 'a\\', '\0', '\n', '%2F', '?', 'a{b}', '[a]', 'a*', '\uD800', '🐼'.repeat(62)]) {
    const name = prefix + 'part.gcode.3mf';
    await rejects(preview({ ...file, name, path: 'sdcard/' + name }), 'changed');
  }
  for (const change of [
    { printerId: other }, { path: 'x' }, { name: 'a.txt', path: 'sdcard/a.txt' }, { size: 1.5 }, { modified: null },
  ]) {
    await rejects(preview({ ...file, ...change }), 'changed');
  }
  await rejects(preview({ ...file, size: 0 }), 'noPreview');
  await rejects(preview({ ...file, size: (16 << 20) + 1 }), 'tooLarge');
  assert.equal(calls.length, 0);
});

test('new root must still contain the exact selection and version; no thumbnail GET on mismatch', async () => {
  const lower = name.toLowerCase();
  for (const items of [[], [{ ...row, size: 1 }], [{ ...row, modified: undefined }],
    [{ ...row, name: lower, path: 'sdcard/' + lower }]]) {
    const { preview, calls } = setup({ listDeviceFiles: { directory, items } });
    await rejects(preview(), 'changed');
    assert.equal(calls.at(-1).method, 'listDeviceFiles');
  }
});

test('preview refreshes again and passes the exact path and version as structured SDK query fields', async () => {
  const { list, preview, calls } = setup();
  const [selected] = await list();
  const blob = await preview(selected);
  assert.equal(blob.type, 'image/png');
  assert.deepEqual(Buffer.from(await blob.arrayBuffer()), png);
  assert.deepEqual(calls.map(c => c.method), [
    'getDevice', 'listDeviceStorages', 'listDeviceFiles', 'getDevice', 'listDeviceStorages', 'listDeviceFiles',
    'getDeviceFileThumbnail',
  ]);
  assert.deepEqual(calls.at(-1).query, { path: file.path, size: file.size, modified: 1735689600 });
  assert.equal(calls.at(-1).path.device_id, id);
});

test('a listing with no timestamp requests the zero version, not a made-up date', async () => {
  const { list, calls, preview } = setup({
    listDeviceFiles: { directory, items: [{ ...row, modified: undefined }] },
    getDeviceFileThumbnail: () => image(png, { ETag: '"65091-0"' }),
  });
  const [selected] = await list();
  assert.equal('modified' in selected, false);
  await preview(selected);
  assert.equal(calls.at(-1).query.modified, 0);
});

test('requires the exact strong ETag of the rechecked file version', async () => {
  const missing = new Response(png, { headers: { 'Content-Type': 'image/png' } });
  for (const answer of [missing, image(png, { ETag: '"65091-1"' }), image(png, { ETag: 'W/"65091-1735689600"' })]) {
    await rejects(setup({ getDeviceFileThumbnail: answer }).preview(), 'changed');
  }
});

test('refuses wrong media type, invalid PNG or oversized image body, even without Content-Length', async () => {
  for (const answer of [
    image(png, { 'Content-Type': 'image/svg+xml' }), image('not a png'), image(png.subarray(0, 12)),
    image(png, { 'Content-Length': '524289' }), image(new Uint8Array((512 << 10) + 1)),
  ]) await rejects(setup({ getDeviceFileThumbnail: answer }).preview(), 'noPreview');
});

test('cancellation and deadlines also stop pending work and suppress subsequent requests', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const before = setup();
  before.controller.abort('selection changed');
  await assert.rejects(before.list(), { name: 'AbortError' });
  assert.equal(before.calls.length, 0);
  for (const cause of ['controller', 'session', 'deadline']) {
    const slow = Promise.withResolvers();
    const api = setup({ listDeviceFiles: () => slow.promise });
    const result = api.preview();
    await settle();
    if (cause === 'deadline') t.mock.timers.tick(40_000);
    else api[cause].abort();
    await assert.rejects(result, cause === 'deadline' ? { code: 'timeout' } : { name: 'AbortError' });
    slow.resolve(root);
    await settle();
    assert.equal(api.calls.at(-1).method, 'listDeviceFiles');
  }
});
