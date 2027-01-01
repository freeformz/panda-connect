import assert from 'node:assert/strict';
import test from 'node:test';
import { readDispatchSnapshot, reviewDispatch, startDispatch } from './dispatch.js';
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
          assert.equal(operation.body, 'application/json');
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
