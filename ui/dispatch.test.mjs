import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { controlAlert } from './controls.js';
import {
  activeJob, alertKey, currentDevices, dispatchAlert, hmsReport, jobThumbnails, observedStages, occupied, printerStatus,
  readDispatchSnapshot, reviewDispatch, revokesReceipt, slicedPlate, stageName, startDispatch, thumbnailBlob, watchDevice }
  from './dispatch.js';
import { stoppedDevice, stoppedJobs, stoppedMutations } from './stopped.fixtures.mjs';

const id = '12222222-3333-4444-8555-666666666666';
const printer = { id, name: 'Bench', connected: true, firmware: '01.12.01.00' };
const file = { printerId: id, path: 'sdcard/bench.gcode.3mf', size: 4096 };
const review = {
  token: 'a'.repeat(32), path: '/sdcard/bench.gcode.3mf', sha256: 'b'.repeat(64), size: 4096,
  slice: { plate: 1, model: 'Bambu Lab X1 Carbon', nozzle: '0.4', filaments: [{ id: 1, material: 'PLA', color: '#112233' }] },
  sources: [{ label: 'A1', material: 'PLA', color: '#112233' }, { label: 'B4', material: 'PETG', color: '#445566' }],
};
const options = { timelapse: false, bed_leveling: true, flow_calibration: false };
const device = {
  ...printer, kind: 'printer', vendor: 'Bambu Lab', model: 'X1 Carbon', driver: 'studio-driver', retired: false,
  actions: ['observe', 'operate'], firmware: '01.12.01.00',
  state: { '/bambu/dispatch_enabled': true, '/state': 'IDLE' },
};

function response(body, status = 200) {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}
function setup({ deviceValue = device, jobs = { current: null }, posts = [] } = {}) {
  const calls = [];
  const host = {
    self: 'driver:studio-driver', namespace: 'com.example.panda', signal: new AbortController().signal,
    client: {
      async getDevice(request) { calls.push({ method: 'getDevice', request }); return deviceValue; },
      async getDeviceJobs(request) { calls.push({ method: 'getDeviceJobs', request }); return typeof jobs === 'function' ? jobs() : jobs; },
      transport: {
        async call(operation, request) {
          assert.equal(operation.body, operation.method === 'post' ? 'application/json' : undefined);
          calls.push({ method: 'post', operation, request });
          const next = posts.shift();
          if (next instanceof Error) throw next;
          return next;
        },
      },
    },
  };
  return { host, calls };
}
function rejects(promise, code) { return assert.rejects(promise, { name: 'Error', code, message: code }); }

test('reviews one exact canonical path with JSON headers and no retry', async () => {
  const api = setup({ posts: [response(review)] });
  const snapshot = await readDispatchSnapshot(api.host, printer, undefined);
  const result = await reviewDispatch(api.host, printer, file, snapshot, undefined);
  assert.deepEqual(result, review);
  const post = api.calls.at(-1);
  assert.equal(post.operation.method, 'post');
  assert.equal(post.operation.path, '/api/v1/modules/{namespace}/dispatch/{device}/review');
  assert.deepEqual(post.request.path, { namespace: api.host.namespace, device: id });
  assert.deepEqual(post.request.body, { path: review.path });
  assert.deepEqual(post.request.header, { 'Content-Type': 'application/json', Accept: 'application/json' });
  assert.equal(api.calls.filter(call => call.method === 'post').length, 1);
});

test('requires every eligibility gate and accepts only the historical FINISHED job shape', async () => {
  for (const change of [
    { actions: ['observe'] }, { connected: false }, { firmware: '01.12.01.01' },
    { state: { ...device.state, '/bambu/dispatch_enabled': false } },
    { issues: [{ reason: 'other', severity: 'info' }] },
  ]) {
    const api = setup({ deviceValue: { ...device, ...change } });
    assert.equal((await readDispatchSnapshot(api.host, printer)).eligible, false);
  }
  const informational = setup({ deviceValue: { ...device, issues: [{ reason: 'no_capability_profile', severity: 'info' }] } });
  assert.equal((await readDispatchSnapshot(informational.host, printer)).eligible, true);
  const finished = {
    ...device, state: { ...device.state, '/bambu/print_error': null, '/bambu/hms': null, '/state': 'FINISHED', '/job/id': 'old',
      '/job/state': 'FINISHED', '/job/outcome': 'finished' },
  };
  const api = setup({
    deviceValue: { ...finished, job: { running: false } },
    jobs: { current: null },
  });
  assert.equal((await readDispatchSnapshot(api.host, printer)).eligible, true);
});

test('active printer alerts make dispatch ineligible without a post', async () => {
  for (const state of [
    { ...device.state, '/bambu/print_error': 1 },
    { ...device.state, '/bambu/hms': [{ code: 1 }] },
  ]) {
    const api = setup({ deviceValue: { ...device, state } });
    const snapshot = await readDispatchSnapshot(api.host, printer);
    assert.equal(snapshot.eligible, false);
    assert.equal(api.calls.filter(call => call.method === 'post').length, 0);
  }
});

test('maps HTTP refusal statuses without exposing or retrying and never posts when unsafe', async () => {
  for (const [status, code] of [[400, 'dispatchMalformed'], [403, 'dispatchForbidden'], [409, 'dispatchUnsafe'], [503, 'dispatchUnavailable']]) {
    const api = setup({ posts: [response({ detail: 'private' }, status)] });
    const snapshot = await readDispatchSnapshot(api.host, printer);
    await rejects(reviewDispatch(api.host, printer, file, snapshot), code);
    assert.equal(api.calls.filter(call => call.method === 'post').length, 1);
  }
  const api = setup({ posts: [response(review)] });
  const snapshot = await readDispatchSnapshot(api.host, printer);
  await rejects(reviewDispatch(api.host, printer, { ...file, size: 4 }, snapshot), 'dispatchMalformed');
  assert.equal(api.calls.filter(call => call.method === 'post').length, 1);
});

test('publishes once, then requires the new matching device job', async () => {
  const api = setup({ posts: [response(review), response({ job_id: 'new-job' })] });
  const before = await readDispatchSnapshot(api.host, printer);
  const checked = await reviewDispatch(api.host, printer, file, before, undefined);
  api.host.client.getDeviceJobs = async request => {
    api.calls.push({ method: 'getDeviceJobs', request });
    return { current: api.calls.filter(call => call.method === 'getDeviceJobs').length > 2
      ? { device_id: id, device_job_id: 'new-job', state: 'PRINTING' } : null };
  };
  const result = await startDispatch(api.host, printer, checked, [{ id: 1, source: 'A1' }], options, before);
  assert.equal(result.job_id, 'new-job');
  assert.equal(api.calls.filter(call => call.method === 'post').length, 2);
  const post = api.calls.filter(call => call.method === 'post').at(-1);
  assert.equal(post.operation.path, '/api/v1/modules/{namespace}/dispatch/{device}/start');
  assert.deepEqual(post.request.body, { token: review.token, sha256: review.sha256, plate: 1,
    selections: [{ id: 1, source: 'A1' }], options, confirm: 'start' });
});

test('sends exactly the chosen print options, copied before the fresh snapshot read', async () => {
  const api = setup({ posts: [response({ job_id: 'new-job' })] });
  const before = await readDispatchSnapshot(api.host, printer);
  let reads = 0;
  const chosen = { flow_calibration: true, timelapse: true, bed_leveling: false };
  api.host.client.getDeviceJobs = async () => {
    chosen.timelapse = false;
    return ++reads > 1 ? { current: { device_id: id, device_job_id: 'new-job' } } : { current: null };
  };
  await startDispatch(api.host, printer, review, [{ id: 1, source: 'A1' }], chosen, before);
  const body = api.calls.find(call => call.method === 'post').request.body;
  assert.deepEqual(body.options, { timelapse: true, bed_leveling: false, flow_calibration: true });
});

test('missing, extra or non-boolean print options never read or post', async () => {
  const api = setup();
  const before = await readDispatchSnapshot(api.host, printer);
  const calls = api.calls.length;
  for (const invalid of [
    undefined, null, {}, { timelapse: false, bed_leveling: true },
    Object.assign(Object.create(options), { timelapse: false, bed_leveling: true, command: false }),
    { ...options, vibration: false }, { timelapse: false, bed_leveling: true, command: false },
    { ...options, timelapse: 0 }, { ...options, bed_leveling: 'true' }, { ...options, flow_calibration: null },
  ]) {
    await rejects(startDispatch(api.host, printer, review, [{ id: 1, source: 'A1' }], invalid, before), 'dispatchUnsafe');
  }
  assert.equal(api.calls.length, calls);
});

test('requires an explicit matching external source and rejects duplicate or C/D mappings', async () => {
  const api = setup({ posts: [response({ job_id: 'new-job' })] });
  const before = await readDispatchSnapshot(api.host, printer);
  const externalReview = { ...review, sources: [{ label: 'external', material: 'PLA', color: '#112233' }] };
  let reads = 0;
  api.host.client.getDeviceJobs = async request => {
    api.calls.push({ method: 'getDeviceJobs', request });
    reads++;
    return reads > 1 ? { current: { device_id: id, device_job_id: 'new-job', state: 'PRINTING' } } : { current: null };
  };
  const result = await startDispatch(api.host, printer, externalReview, [{ id: 1, source: 'external' }], options, before);
  assert.equal(result.job_id, 'new-job');
  const missingExternal = { ...review, sources: [{ label: 'A1', material: 'PLA', color: '#112233' }] };
  const second = setup();
  const snapshot = await readDispatchSnapshot(second.host, printer);
  await rejects(startDispatch(second.host, printer, missingExternal, [{ id: 1, source: 'external' }], options, snapshot), 'dispatchUnsafe');
  await rejects(startDispatch(second.host, printer, review, [{ id: 1, source: 'C1' }], options, snapshot), 'dispatchUnsafe');
  const mixed = { ...review, slice: { ...review.slice, filaments: [
    ...review.slice.filaments, { id: 2, material: 'PLA', color: '#445566' },
  ] }, sources: [...review.sources, { label: 'external', material: 'PLA', color: '#112233' }] };
  await rejects(startDispatch(second.host, printer, mixed, [{ id: 1, source: 'external' }, { id: 2, source: 'A1' }], options, snapshot), 'dispatchUnsafe');
  const duplicate = { ...review, slice: { ...review.slice, filaments: [
    ...review.slice.filaments, { id: 2, material: 'PLA', color: '#445566' },
  ] } };
  await rejects(startDispatch(second.host, printer, duplicate, [{ id: 1, source: 'A1' }, { id: 2, source: 'A1' }], options, snapshot), 'dispatchUnsafe');
});

test('current jobs always preclude dispatch, even when terminal-looking', async () => {
  const api = setup({ jobs: { current: { device_id: id, device_job_id: 'old', state: 'FINISHED', running: false } } });
  const snapshot = await readDispatchSnapshot(api.host, printer);
  assert.equal(snapshot.eligible, false);
});

test('never retries an ambiguous start or accepts an external source for multiple filaments', async () => {
  const api = setup({ posts: [response({ job_id: 'new-job' })] });
  const before = await readDispatchSnapshot(api.host, printer);
  const checked = { ...review, slice: { ...review.slice, filaments: [
    ...review.slice.filaments, { id: 2, material: 'PETG', color: '#445566' },
  ] } };
  await rejects(startDispatch(api.host, printer, checked, [{ id: 1, source: 'external' }, { id: 2, source: 'B4' }], options, before), 'dispatchUnsafe');
  assert.equal(api.calls.filter(call => call.method === 'post').length, 0);
});

test('a verified clean stop with a strong task ID allows one explicit review and start', async () => {
  const api = setup({ deviceValue: stoppedDevice(), posts: [response(review), response({ job_id: 'task:2287' })] });
  let started = false;
  api.host.client.getDeviceJobs = async () => started
    ? { current: { device_id: id, device_job_id: 'task:2287', state: 'PRINTING' }, last: stoppedJobs().last }
    : stoppedJobs();
  const before = await readDispatchSnapshot(api.host, printer);
  assert.equal(before.eligible, true);
  const checked = await reviewDispatch(api.host, printer, file, before);
  assert.equal(api.calls.filter(call => call.method === 'post').length, 1);
  const call = api.host.client.transport.call;
  api.host.client.transport.call = async (...args) => {
    started = true;
    return call(...args);
  };
  const result = await startDispatch(api.host, printer, checked, [{ id: 1, source: 'A1' }], options, before);
  assert.equal(result.job_id, 'task:2287');
  assert.equal(api.calls.filter(call => call.method === 'post').length, 2);
});

test('an unverified stop is ineligible and never posts', async () => {
  for (const [name, mutate] of stoppedMutations) {
    const deviceValue = stoppedDevice();
    const jobs = stoppedJobs();
    mutate(deviceValue, jobs);
    const api = setup({ deviceValue, jobs });
    const snapshot = await readDispatchSnapshot(api.host, printer);
    assert.equal(snapshot.eligible, false, name);
    await rejects(reviewDispatch(api.host, printer, file, snapshot), 'dispatchUnsafe');
    assert.equal(api.calls.filter(call => call.method === 'post').length, 0, name);
  }
});

test('a clean stop keeps every existing dispatch gate', async () => {
  for (const change of [
    { actions: ['observe'] }, { connected: false }, { firmware: '01.12.01.01' },
    { issues: [{ reason: 'other', severity: 'info' }] },
    { state: { ...stoppedDevice().state, '/bambu/dispatch_enabled': false } },
  ]) {
    const api = setup({ deviceValue: { ...stoppedDevice(), ...change }, jobs: stoppedJobs() });
    assert.equal((await readDispatchSnapshot(api.host, printer)).eligible, false, JSON.stringify(change));
  }
});

test('a stop that stops being clean after review is never started', async () => {
  const deviceValue = stoppedDevice();
  const api = setup({ deviceValue, jobs: stoppedJobs(), posts: [response(review)] });
  const before = await readDispatchSnapshot(api.host, printer);
  const checked = await reviewDispatch(api.host, printer, file, before);
  deviceValue.state = { ...deviceValue.state, '/temperature/bed_target': 60 };
  await rejects(startDispatch(api.host, printer, checked, [{ id: 1, source: 'A1' }], options, before), 'dispatchUnsafe');
  assert.equal(api.calls.filter(call => call.method === 'post').length, 1);
});

test('a stopped job replaced between review and start blocks the options POST', async () => {
  const deviceValue = stoppedDevice();
  const jobs = stoppedJobs();
  const api = setup({ deviceValue, jobs: () => structuredClone(jobs), posts: [response(review)] });
  const before = await readDispatchSnapshot(api.host, printer);
  const checked = await reviewDispatch(api.host, printer, file, before);
  jobs.last = { ...jobs.last, id: 'replacement' };
  deviceValue.job = { ...deviceValue.job, id: jobs.last.id };
  assert.notEqual(before.jobs.last.id, jobs.last.id);
  await rejects(startDispatch(api.host, printer, checked, [{ id: 1, source: 'A1' }], options, before), 'dispatchUnsafe');
  assert.equal(api.calls.filter(call => call.method === 'post').length, 1);
});

const lens = { attr: 201326848, code: 65540 };
const idleLens = { ...device.state, '/bambu/gcode_state': 'IDLE', '/bambu/print_error': 0, '/bambu/hms': [lens] };
const finishedLens = { ...idleLens, '/state': 'FINISHED', '/bambu/gcode_state': 'FINISH', '/job/id': 'old',
  '/job/state': 'FINISHED', '/job/outcome': 'finished' };

test('an idle or finished X1C may review and start with only the lens notice', async () => {
  for (const state of [idleLens, finishedLens]) {
    const posts = [response(review), response({ job_id: 'new-job' })];
    const api = setup({ deviceValue: { ...device, state }, posts });
    let started = false;
    api.host.client.getDeviceJobs = async () => ({
      current: started ? { device_id: id, device_job_id: 'new-job', state: 'PRINTING' } : null,
    });
    const before = await readDispatchSnapshot(api.host, printer);
    assert.equal(before.eligible, true);
    // The dispatch tolerance does not loosen the strict control gate.
    assert.equal(controlAlert(state), 'controlsAlert');
    const checked = await reviewDispatch(api.host, printer, file, before);
    const call = api.host.client.transport.call;
    api.host.client.transport.call = async (...args) => {
      started = true;
      return call(...args);
    };
    await startDispatch(api.host, printer, checked, [{ id: 1, source: 'A1' }], options, before);
    assert.equal(api.calls.filter(item => item.method === 'post').length, 2);
  }
});

test('the lens exception rejects every other state, firmware, model, error and HMS shape', async () => {
  const other = { attr: 50337024, code: 131075 };
  const changes = [
    ...[idleLens, finishedLens].flatMap(state => [
      ...[[lens, lens], [lens, other], [lens, null], [other], [{ ...lens, extra: 1 }], [{ attr: lens.attr }],
        [{ attr: String(lens.attr), code: lens.code }], [{ attr: lens.attr, code: String(lens.code) }],
        [{ attr: lens.attr, code: lens.code + 1 }], [[lens.attr, lens.code]], [lens.code], lens, '[]']
        .map(hms => ({ state: { ...state, '/bambu/hms': hms } })),
      ...[undefined, null, '0', 1, 0x0300400c].map(error => ({ state: { ...state, '/bambu/print_error': error } })),
      ...[undefined, null, 'FAILED', 'RUNNING', 'PAUSE', 'PREPARE']
        .map(gcode => ({ state: { ...state, '/bambu/gcode_state': gcode } })),
      { state, firmware: '01.12.01.01' }, { state, model: 'P1S' }, { state, vendor: 'Other' },
    ]),
    { state: { ...idleLens, '/bambu/gcode_state': 'FINISH' } },
    { state: { ...finishedLens, '/bambu/gcode_state': 'IDLE' } },
    ...['STOPPED', 'ERROR', 'PRINTING', 'PAUSED', 'BUSY'].map(value => ({ state: { ...idleLens, '/state': value } })),
  ];
  for (const change of changes) {
    const deviceValue = { ...device, ...change };
    assert.notEqual(dispatchAlert(deviceValue), null, JSON.stringify(change));
    if (deviceValue.model !== 'X1 Carbon' || deviceValue.vendor !== 'Bambu Lab') continue;
    const api = setup({ deviceValue });
    const snapshot = await readDispatchSnapshot(api.host, printer);
    assert.equal(snapshot.eligible, false, JSON.stringify(change));
    await rejects(reviewDispatch(api.host, printer, file, snapshot), 'dispatchUnsafe');
  }
  const stopped = stoppedDevice();
  stopped.state['/bambu/hms'] = [lens];
  const api = setup({ deviceValue: stopped, jobs: stoppedJobs() });
  assert.equal((await readDispatchSnapshot(api.host, printer)).eligible, false);
});

test('the lens exception keeps every other gate and never revives a review that gained another issue', async () => {
  const deviceValue = { ...device, state: idleLens };
  for (const change of [
    { actions: ['observe'] }, { connected: false }, { issues: [{ reason: 'other', severity: 'info' }] },
    { state: { ...idleLens, '/bambu/dispatch_enabled': false } }, { state: { ...idleLens, '/job/id': 'task:1' } },
  ]) {
    const api = setup({ deviceValue: { ...deviceValue, ...change } });
    assert.equal((await readDispatchSnapshot(api.host, printer)).eligible, false, JSON.stringify(change));
  }
  const busy = setup({ deviceValue, jobs: { current: { device_id: id } } });
  assert.equal((await readDispatchSnapshot(busy.host, printer)).eligible, false);
  const api = setup({ deviceValue, posts: [response(review)] });
  const before = await readDispatchSnapshot(api.host, printer);
  const checked = await reviewDispatch(api.host, printer, file, before);
  deviceValue.state = { ...idleLens, '/bambu/hms': [lens, { attr: 1, code: 2 }] };
  await rejects(startDispatch(api.host, printer, checked, [{ id: 1, source: 'A1' }], options, before),
    'dispatchUnsafe');
  assert.equal(api.calls.filter(call => call.method === 'post').length, 1);
});

test('reports HMS entries only as numeric codes with local advice', async () => {
  const entry = code => {
    const [a, b, c, d] = code.split('-');
    return { attr: Number.parseInt(a + b, 16), code: Number.parseInt(c + d, 16) };
  };
  const known = {
    '0300-0900-0002-0003': 'hmsExtrusion', '0C00-0300-0003-0008': 'hmsSpaghetti',
    '0C00-0300-0003-001B': 'hmsSpaghetti', '0C00-0100-0002-0008': 'hmsCameraImage',
    '12FF-8000-0002-0001': 'hmsSpool', '0701-7000-0002-0002': 'hmsAmsB1', '0C00-0100-0001-0004': 'hmsLens',
    'FFFF-FFFF-0000-0001': 'hmsUnknown',
  };
  const report = hmsReport({ ...device, state: { ...idleLens, '/bambu/hms': Object.keys(known).map(entry) } });
  assert.deepEqual(report.issues, Object.entries(known).map(([code, advice]) => ({ code, advice })));
  assert.deepEqual([report.unreadable, report.lensOnly, report.restricted], [false, false, false]);
  assert.deepEqual(hmsReport({ ...device, state: idleLens }),
    { issues: [{ code: '0C00-0100-0001-0004', advice: 'hmsLens' }], unreadable: false, lensOnly: true,
      restricted: false });
  assert.equal(hmsReport({ ...device, state: { ...idleLens, '/state': 'PRINTING' } }).restricted, true);
  for (const hms of [[{ attr: 'private text', code: 1 }], [{ attr: -1, code: 1 }], [{ attr: 2 ** 32, code: 1 }],
    [{ attr: 1.5, code: 1 }], [null], ['private text'], 'private text', {}]) {
    const unread = hmsReport({ ...device, state: { ...idleLens, '/bambu/hms': hms } });
    assert.deepEqual([unread.issues, unread.unreadable, unread.lensOnly], [[], true, false], JSON.stringify(hms));
  }
  for (const hms of [undefined, null, []]) {
    const none = hmsReport({ ...device, state: { ...idleLens, '/bambu/hms': hms } });
    assert.deepEqual([none.issues, none.unreadable, none.lensOnly], [[], false, false]);
  }
  const [en, de] = await Promise.all(['en', 'de'].map(async language =>
    JSON.parse(await readFile(new URL(`locales/${language}.json`, import.meta.url), 'utf8'))));
  assert.deepEqual(Object.keys(de).sort(), Object.keys(en).sort());
  for (const advice of [...Object.values(known), 'hmsUnreadable', 'hmsGuidance', 'hmsTitle', 'hmsLensTitle',
    'hmsLensControls']) {
    assert.ok(en[advice] && de[advice], advice);
  }
});

test('the running lens notice keeps a receipt but never enables a new dispatch or control', () => {
  const state = { ...idleLens, '/state': 'PRINTING', '/bambu/gcode_state': 'RUNNING' };
  const running = { ...device, state };
  assert.equal(revokesReceipt(running), false);
  assert.equal(dispatchAlert(running), 'controlsAlert');
  assert.equal(controlAlert(state), 'controlsAlert');
  for (const change of [{ '/bambu/hms': [lens, lens] }, { '/bambu/print_error': 1 },
    { '/state': 'PAUSED' }, { '/bambu/gcode_state': 'FAILED' }]) {
    assert.equal(revokesReceipt({ ...device, state: { ...state, ...change } }), true);
  }
});

const hmsDevice = hms => ({ ...device, state: { ...device.state, '/bambu/gcode_state': 'IDLE', '/bambu/print_error': 0,
  '/bambu/hms': hms } });
const notice = { attr: 201326848, code: 65540 };

test('a fresh read supersedes only an unchanged fleet row', () => {
  const lensRow = hmsDevice([notice]);
  const mixedRow = hmsDevice([notice, { attr: 1, code: 2 }]);
  const blocked = (fresh, fleet) => currentDevices(fresh, fleet).some(item => !!dispatchAlert(item));
  // A stale mixed fleet row gives way to a newer lens-only read, and a cleared notice disappears.
  assert.equal(blocked({ device: lensRow, fleetKey: alertKey(mixedRow) }, mixedRow), false);
  assert.deepEqual(currentDevices({ device: hmsDevice([]), fleetKey: alertKey(lensRow) }, lensRow), [hmsDevice([])]);
  // A second HMS-only issue the fleet never delivers still blocks.
  assert.equal(blocked({ device: mixedRow, fleetKey: alertKey(lensRow) }, lensRow), true);
  // A fleet change after the read began applies at once.
  assert.equal(blocked({ device: lensRow, fleetKey: alertKey(lensRow) }, mixedRow), true);
  assert.equal(blocked(null, mixedRow), true);
});

test('watches one device with bounded, non-overlapping reads only while visible', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { setImmediate: settle } = await import('node:timers/promises');
  const api = setup();
  const seen = [];
  const signals = [];
  let visible = false;
  let hang = true;
  api.host.client.getDevice = async (request, signal) => {
    signals.push(signal);
    return hang ? new Promise(() => {}) : device;
  };
  const stop = watchDevice(api.host, printer, { visible: () => visible, before: () => 'mark',
    onDevice: (value, mark) => seen.push([value.id, mark]) });
  const tick = async milliseconds => { t.mock.timers.tick(milliseconds); await settle(); };
  await tick(20_000);
  assert.equal(signals.length, 0);
  visible = true;
  await tick(4000);
  await tick(3999);
  assert.equal(signals.length, 1);
  await tick(1);
  assert.equal(signals[0].aborted, true);
  hang = false;
  await tick(4000);
  assert.deepEqual(seen, [[id, 'mark']]);
  hang = true;
  await tick(4000);
  stop();
  assert.equal(signals.at(-1).aborted, true);
  await tick(20_000);
  assert.equal(signals.length, 3);
  assert.equal(api.calls.length, 0);
});

test('a lagging fleet gcode_state keeps the receipt for a preparing or running lens-only job, and nothing else', () => {
  const row = (state, gcode, hms = [notice]) =>
    ({ ...device, state: { ...hmsDevice(hms).state, '/state': state, '/bambu/gcode_state': gcode } });
  for (const state of ['BUSY', 'PRINTING']) {
    for (const gcode of ['IDLE', 'FINISH']) {
      assert.equal(revokesReceipt(row(state, gcode), true), false);
      // A fresh read gets no such allowance, and the row still blocks review and start.
      assert.equal(revokesReceipt(row(state, gcode)), true);
      assert.equal(dispatchAlert(row(state, gcode)), 'controlsAlert');
    }
    assert.equal(revokesReceipt(row(state, 'FAILED'), true), true);
    assert.equal(revokesReceipt(row(state, 'IDLE', [notice, { attr: 1, code: 2 }]), true), true);
  }
  assert.equal(revokesReceipt(row('BUSY', 'PREPARE')), false);
  assert.equal(revokesReceipt(row('PRINTING', 'RUNNING')), false);
  for (const state of ['PAUSED', 'ERROR', 'STOPPED']) assert.equal(revokesReceipt(row(state, 'IDLE'), true), true);
});

// Only the parts the UI checks: signature, IHDR bounds and end marker.
function png(width = 120, height = 90, length = 64) {
  const bytes = Buffer.alloc(length);
  bytes.set([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
  bytes.writeUInt32BE(13, 8);
  bytes.write('IHDR', 12);
  bytes.writeUInt32BE(width, 16);
  bytes.writeUInt32BE(height, 20);
  bytes.write('IEND', length - 8);
  return bytes.toString('base64');
}
const badThumbnails = [
  undefined, null, 5, '', 'not base64', png().replace(/=+$/, ''), `${png().slice(0, -4)}-_==`, `data:image/png;base64,${png()}`,
  Buffer.alloc(64).toString('base64'), png(121, 1), png(1, 121), png(0, 1), png(1, 1, 44), png(1, 1, (64 << 10) + 1),
];

test('accepts only a small standard base64 PNG as a thumbnail', async () => {
  for (const value of [png(), png(1, 1, 45), png(120, 120, 64 << 10)]) {
    const blob = thumbnailBlob(value);
    assert.equal(blob.type, 'image/png');
    assert.equal(Buffer.from(await blob.arrayBuffer()).toString('base64'), value);
  }
  for (const value of badThumbnails) assert.equal(thumbnailBlob(value), null, String(value).slice(0, 40));
});

test('a review with a valid, invalid or missing thumbnail reviews and starts alike', async () => {
  for (const thumbnail_png of [png(), 'broken', null]) {
    const api = setup({ posts: [response({ ...review, thumbnail_png }), response({ job_id: 'new-job' })] });
    let reads = 0;
    api.host.client.getDeviceJobs = async () => ({
      current: ++reads > 2 ? { device_id: id, device_job_id: 'new-job' } : null,
    });
    const before = await readDispatchSnapshot(api.host, printer);
    const checked = await reviewDispatch(api.host, printer, file, before);
    await startDispatch(api.host, printer, checked, [{ id: 1, source: 'A1' }], options, before);
    const body = api.calls.filter(call => call.method === 'post').at(-1).request.body;
    assert.deepEqual(Object.keys(body), ['token', 'sha256', 'plate', 'selections', 'options', 'confirm']);
  }
});

const hostJob = '01920000-aaaa-7bbb-8ccc-1234567890ab';
const printing = {
  ...device, capability_epoch: 3, job: { id: hostJob, running: true },
  state: { ...device.state, '/state': 'PRINTING', '/job/id': 'task:7' },
};
const answer = { job_id: hostJob, device_job_id: 'task:7', current: true, thumbnail_png: png() };

async function thumbnails(answers) {
  const { setImmediate: settle } = await import('node:timers/promises');
  const api = setup({ posts: answers });
  const shown = [];
  const watcher = jobThumbnails(api.host, printer, value => shown.push(value && { current: value.current }));
  const observe = async value => { watcher.observe(value); for (let i = 0; i < 5; i++) await settle(); };
  return { api, shown, watcher, observe, gets: () => api.calls.length };
}

test('reads a job thumbnail once per job or state change through one bodiless GET', async () => {
  const last = { ...printing, job: { id: hostJob, running: false }, state: { ...printing.state, '/state': 'FINISHED' } };
  const view = await thumbnails([response(answer), response(answer), response({ ...answer, current: false })]);
  await view.observe(printing);
  await view.observe(structuredClone(printing));
  await view.observe({ ...printing, state: { ...printing.state, '/temperature/bed': 60 } });
  assert.equal(view.gets(), 1);
  const [get] = view.api.calls;
  assert.equal(get.operation.method, 'get');
  assert.equal(get.operation.path, '/api/v1/modules/{namespace}/jobs/{device}/thumbnail');
  assert.deepEqual(get.request, { path: { namespace: view.api.host.namespace, device: id },
    header: { Accept: 'application/json', 'Cache-Control': 'no-cache, no-store' } });
  // A pause rechecks without blanking the same job's picture; the end of the job replaces it.
  await view.observe({ ...printing, state: { ...printing.state, '/state': 'PAUSED' } });
  assert.deepEqual(view.shown, [{ current: true }, { current: true }]);
  await view.observe(last);
  assert.equal(view.gets(), 3);
  assert.deepEqual(view.shown.slice(2), [null, { current: false }]);
});

test('stops after three unsuccessful thumbnail reads for an unchanged job', async () => {
  for (const reply of [
    response({}), response({ ...answer, job_id: '01920000-aaaa-7bbb-8ccc-1234567890ac' }),
    response({ ...answer, device_job_id: 'task:8' }), response({ ...answer, current: false }),
    response({ ...answer, current: 'true' }), response({ ...answer, extra: 1 }), response({ ...answer, thumbnail_png: 'x' }),
    response(answer, 503), response(null), new Response('<html>', { headers: { 'Content-Type': 'text/html' } }),
    new Error('private network text'),
  ]) {
    const view = await thumbnails([reply, response({}), response({}), response(answer)]);
    for (let i = 0; i < 8; i++) await view.observe(printing);
    assert.deepEqual([view.gets(), view.shown], [3, []]);
  }
});

test('never asks without a connected operator, dispatch and a job, and drops the picture when that ends', async () => {
  for (const change of [
    { actions: ['observe'] }, { connected: false }, { retired: true }, { driver: 'other' }, { model: 'P1S' },
    { job: null }, { job: { id: 'job', running: true } }, { job: { id: hostJob } },
    { state: { ...printing.state, '/bambu/dispatch_enabled': false } },
    { state: { ...printing.state, '/job/id': '' } }, { state: null },
  ]) {
    const view = await thumbnails([response(answer), response(answer)]);
    await view.observe({ ...printing, ...change });
    assert.equal(view.gets(), 0, JSON.stringify(change));
    await view.observe(printing);
    await view.observe({ ...printing, ...change });
    assert.deepEqual(view.shown, [{ current: true }, null], JSON.stringify(change));
    // Only the regained state is a new reason to ask.
    await view.observe(printing);
    assert.equal(view.gets(), 2);
  }
});

test('a late thumbnail answer never replaces the next job or returns after clearing', async () => {
  const held = [];
  const view = await thumbnails([]);
  view.api.host.client.transport.call = (operation, request, signal) =>
    new Promise(resolve => held.push({ resolve, signal }));
  await view.observe(printing);
  await view.observe({ ...printing, job: { id: hostJob, running: false } });
  assert.equal(held[0].signal.aborted, true);
  held[0].resolve(response(answer));
  view.watcher.clear();
  assert.equal(held[1].signal.aborted, true);
  held[1].resolve(response({ ...answer, current: false }));
  await view.observe({ ...printing, job: null });
  assert.deepEqual(view.shown, []);
});

test('reports a failed or unusable watched read as stale', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { setImmediate: settle } = await import('node:timers/promises');
  const api = setup();
  const replies = [new Error('denied'), { ...device, connected: false }, device];
  api.host.client.getDevice = async () => {
    const next = replies.shift();
    if (next instanceof Error) throw next;
    return next;
  };
  const events = [];
  const stop = watchDevice(api.host, printer, { visible: () => true, before: () => null,
    onDevice: () => events.push('fresh'), onStale: () => events.push('stale') });
  for (let i = 0; i < 3; i++) {
    await settle();
    t.mock.timers.tick(4000);
  }
  stop();
  assert.deepEqual(events, ['stale', 'stale', 'fresh']);
});

test('names the Micro Lidar lens and the thumbnail strings in both languages', async () => {
  for (const language of ['en', 'de']) {
    const strings = JSON.parse(await readFile(new URL(`locales/${language}.json`, import.meta.url), 'utf8'));
    assert.match(strings.hmsLensTitle, /Micro.Lidar/);
    assert.match(strings.hmsLens, language === 'en' ? /Micro Lidar lens.*idle and cool.*Power off.*isopropyl.*refresh/
      : /Micro-Lidar-Objektiv.*stillsteht.*abgekühlt.*aus.*Isopropanol.*aktualisieren/);
    for (const key of ['thumbnailReviewAlt', 'jobThumbnailCurrent', 'jobThumbnailLast', 'jobThumbnailCurrentAlt',
      'jobThumbnailLastAlt', 'jobThumbnailNote']) assert.ok(strings[key], key);
  }
});

test('a fresh device read recovers an early thumbnail miss and a busy cache without repeating a command', async () => {
  const view = await thumbnails([response({}), response({}, 409), response(answer)]);
  for (let i = 0; i < 6; i++) await view.observe(printing);
  assert.equal(view.gets(), 3);
  assert.ok(view.api.calls.every(call => call.operation.method === 'get'));
  assert.deepEqual(view.shown, [{ current: true }]);
});

test('header status reports only known states, with offline and alerts first', () => {
  const printing = { state: { '/state': 'PRINTING' } };
  assert.equal(printerStatus(printing), 'statusPrinting');
  assert.equal(printerStatus(printing, { attention: true }), 'statusAttention');
  assert.equal(printerStatus(printing, { offline: true, attention: true }), 'statusOffline');
  for (const value of [undefined, null, { state: {} }, { state: { '/state': 'toString' } }]) {
    assert.equal(printerStatus(value), '');
  }
});

test('the active job appears only while one runs and never shows guessed readings', () => {
  const state = { '/state': 'PAUSED', '/job/display': 'bench', '/job/progress': 41.6, '/job/time_remaining': 90 };
  assert.deepEqual(activeJob({ state }), { name: 'bench', progress: 42, remaining: 90 });
  assert.deepEqual(activeJob({ state: { '/state': 'PRINTING', '/job/progress': 101, '/job/time_remaining': '90' } }),
    { name: '', progress: null, remaining: null });
  assert.equal(activeJob({ state: { '/state': 'PRINTING' } }, 'fallback').name, 'fallback');
  assert.equal(activeJob({ state: { '/state': 'BUSY' }, job: { running: true, progress: 3 } }).progress, 3);
  for (const device of [null, {}, { state: { '/state': 'IDLE', '/job/progress': 100 } },
    { state: { '/state': 'FINISHED' }, job: { running: false } }]) {
    assert.equal(activeJob(device), null);
  }
});

test('a running or unknown state and a running job all end review eligibility', () => {
  for (const state of ['IDLE', 'FINISHED', 'STOPPED', undefined]) {
    assert.equal(occupied({ state: { '/state': state } }), false);
  }
  for (const state of ['PRINTING', 'PAUSED', 'BUSY', 'ERROR', 'UNKNOWN', null]) {
    assert.equal(occupied({ state: { '/state': state } }), true);
  }
  assert.equal(occupied({ state: { '/state': 'IDLE' }, job: { running: true } }), true);
});

const stages = { job_id: 'task:7', current: 9, recent: [2, 3, 9], truncated: false, seen: [3, 9] };
const staged = (state = {}, change = {}) => ({ ...device, state: { ...device.state, '/job/id': 'task:7',
  '/state': 'PRINTING', '/bambu/gcode_state': 'RUNNING', '/bambu/stages': { ...stages, ...change }, ...state } });

test('shows stages only for the exact job of a connected device that is running it or has just ended it', () => {
  assert.deepEqual(observedStages(staged()), { jobId: 'task:7', gcode: 'RUNNING', active: true, current: 9,
    recent: [2, 3, 9], seen: [3, 9], truncated: false });
  const words = { PREPARE: ['BUSY'], RUNNING: ['PRINTING'], PAUSE: ['PAUSED'], FINISH: ['FINISHED'],
    FAILED: ['ERROR', 'STOPPED'] };
  const hosts = ['IDLE', 'BUSY', 'PRINTING', 'PAUSED', 'FINISHED', 'STOPPED', 'ERROR', 'UNKNOWN', undefined];
  // Every other pairing of the two state words contradicts itself.
  for (const gcode of [...Object.keys(words), 'IDLE', 'SLICING', undefined]) {
    for (const host of hosts) {
      const read = observedStages(staged({ '/state': host, '/bambu/gcode_state': gcode }));
      const label = `${host} ${gcode}`;
      if (!words[gcode]?.includes(host)) assert.equal(read, null, label);
      else if (gcode === 'FINISH' || gcode === 'FAILED') {
        assert.deepEqual([read.active, read.current, read.seen], [false, null, [3, 9]], label);
      } else assert.deepEqual([read.active, read.current], [true, 9], label);
    }
  }
  for (const state of [
    { '/job/id': 'task:8' }, { '/job/id': null }, { '/job/id': '' }, { '/job/id': undefined },
    { '/bambu/stages': null }, { '/bambu/stages': undefined }, { '/bambu/stages': [] },
  ]) assert.equal(observedStages(staged(state)), null, JSON.stringify(state));
  assert.equal(observedStages({ ...staged(), connected: false }), null);
  assert.equal(observedStages(null), null);
});

test('a host job naming another device job hides its stages', () => {
  for (const job of [undefined, null, {}, { device_job_id: null }, { device_job_id: 'task:7' }]) {
    assert.equal(observedStages({ ...staged(), job }).current, 9, JSON.stringify(job));
  }
  for (const device_job_id of ['task:8', 'subtask:7', '', 7]) {
    assert.equal(observedStages({ ...staged(), job: { device_job_id } }), null, JSON.stringify(device_job_id));
  }
});

test('unknown stages stay unknown and malformed or contradictory observations are dropped whole', () => {
  for (const current of [null, 255]) assert.equal(observedStages(staged({}, { current })).current, null);
  for (const current of [0, 254]) {
    assert.equal(observedStages(staged({}, { current, recent: [current] })).current, current);
  }
  assert.equal(observedStages(staged({}, { current: null, recent: [], seen: [] })).current, null);
  const full = Array.from({ length: 32 }, (_, i) => i);
  const long = { current: 31, recent: full, truncated: true, seen: [11, 10, 9, 3] };
  assert.deepEqual(observedStages(staged({}, long)).recent, full);
  for (const change of [
    { current: -1 }, { current: 256 }, { current: 1.5 }, { current: '9' }, { current: undefined },
    { current: 3 }, { current: 10 }, { recent: [] }, { recent: [9, 3] }, { current: undefined, recent: [] },
    { recent: null }, { current: 31, recent: [...full, 31] }, { recent: [null, 9] }, { recent: ['3', 9] },
    { recent: [255, 9] }, { current: null, recent: [9, 255] }, { current: 255, recent: [255] },
    { seen: undefined }, { seen: [2] }, { seen: [3, 3] }, { seen: [3, 9, 10, 11, 3] }, { truncated: undefined },
    { truncated: 'false' },
  ]) assert.equal(observedStages(staged({}, change)), null, JSON.stringify(change));
  // An ended job has no current stage, but a contradiction still counts against its report.
  const ended = { '/state': 'FINISHED', '/bambu/gcode_state': 'FINISH' };
  assert.equal(observedStages(staged(ended, { current: 3 })), null);
});

// As the host translates: a missing key comes back raw, which no rendering may show.
const translator = async lang => {
  const strings = JSON.parse(await readFile(new URL(`./locales/${lang}.json`, import.meta.url), 'utf8'));
  return (key, values) => (strings[key] ?? key).replace(/\{(\w+)\}/g, (all, name) => values?.[name] ?? all);
};

test('names every verified stage with its code in both languages', async () => {
  const [en, de] = await Promise.all(['en', 'de'].map(translator));
  for (const t of [en, de]) {
    for (let code = 0; code <= 77; code++) {
      const label = stageName(t, code);
      assert.ok(label.endsWith(` (${code})`) && !label.includes('stage'), label);
    }
  }
  const english = {
    0: 'Printing', 9: 'Scanning bed surface', 10: 'Inspecting first layer', 15: 'Checking extruder temperature',
    50: 'Adjusting bed temperature', 54: 'Waiting for bed temperature',
    65: 'Calibrating nozzle clumping detection position', 77: 'Preparing AMS',
  };
  for (const [code, name] of Object.entries(english)) assert.equal(stageName(en, Number(code)), `${name} (${code})`);
  assert.equal(stageName(de, 0), 'Drucken (0)');
  assert.equal(stageName(de, 10), 'Erste Schicht wird geprüft (10)');
  assert.equal(stageName(de, 54), 'Warten auf Heizbetttemperatur (54)');
});

test('an unrecognized stage keeps only its number and no stage stays unknown', async () => {
  const [en, de] = await Promise.all(['en', 'de'].map(translator));
  for (const code of [78, 254]) {
    assert.deepEqual([stageName(en, code), stageName(de, code)], [`Stage ${code}`, `Phase ${code}`]);
  }
  for (const code of [null, 255]) {
    assert.deepEqual([stageName(en, code), stageName(de, code)], ['Unknown', 'Unbekannt']);
  }
});

test('stage observations change no alert, eligibility or job display', async () => {
  const api = setup({ deviceValue: { ...device, state: { ...device.state, '/bambu/stages': stages } } });
  assert.equal((await readDispatchSnapshot(api.host, printer)).eligible, true);
  assert.equal(occupied(staged({ '/state': 'IDLE' })), false);
  assert.equal(alertKey(staged()), alertKey(staged({}, { current: 10 })));
});

test('names a sliced plate only by its exact value and never sends it back', async () => {
  const known = ['cool_plate', 'eng_plate', 'hot_plate', 'textured_plate', 'supertack_plate', 'textured_cool_plate',
    '3d_effect_plate'];
  for (const bed_type of known) assert.equal(slicedPlate({ slice: { bed_type } }), bed_type);
  for (const bed_type of [undefined, null, '', 'auto', 'Textured_Plate', ' hot_plate', 7, ['hot_plate']]) {
    assert.equal(slicedPlate({ slice: { bed_type } }), null, String(bed_type));
  }
  assert.equal(slicedPlate(null), null);

  // Neither a named plate nor an unusable value changes what is reviewed or started.
  for (const bed_type of ['textured_plate', 'something else']) {
    const sliced = { ...review, slice: { ...review.slice, bed_type } };
    const api = setup({ posts: [response(sliced), response({ job_id: 'new-job' })] });
    const before = await readDispatchSnapshot(api.host, printer);
    const checked = await reviewDispatch(api.host, printer, file, before);
    assert.deepEqual(checked, sliced);
    await rejects(startDispatch(api.host, printer, checked, [{ id: 1, source: 'A1' }], options, before),
      'dispatchUncertain');
    assert.deepEqual(api.calls.filter(call => call.method === 'post').at(-1).request.body, { token: review.token,
      sha256: review.sha256, plate: 1, selections: [{ id: 1, source: 'A1' }], options, confirm: 'start' });
  }
});
