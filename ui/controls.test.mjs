import assert from 'node:assert/strict';
import { setImmediate as settle } from 'node:timers/promises';
import test from 'node:test';
import { cleanStopped, controlsOutdated, readControls, sendControl, VERBS } from './controls.js';
import { stoppedDevice, stoppedJobs, stoppedMutations } from './stopped.fixtures.mjs';

const id = '12222222-3333-4444-8555-666666666666';
const printer = { id, name: 'Bench', connected: true, firmware: '0' };
const baseState = {
  '/state': 'PRINTING', '/bambu/gcode_state': 'RUNNING', '/job/id': 'task:42',
  '/bambu/controls_enabled': true, '/bambu/control_token': '0123456789abcdef0123456789abcdef',
  '/bambu/print_error': 0, '/bambu/hms': [],
};
const current = { device_id: id, device_job_id: 'task:42', id: '0199e3a4-5bb5-7aac-8a2c-9c3982e6373f',
  display_name: 'Benchy', state: 'PRINTING', path: '/usb/benchy.gcode', progress: 37 };
function setup(overrides = {}) {
  const calls = [];
  const session = new AbortController();
  const device = { ...printer, kind: 'printer', vendor: 'Bambu Lab', model: 'X1 Carbon', driver: 'panda',
    connected: true, capability_epoch: 1, actions: ['observe', 'operate'], verbs: Object.values(VERBS), state: baseState,
    job: { device_job_id: 'task:42', id: current.id, running: true, state: 'PRINTING' }, ...overrides.device };
  device.job = { ...device.job, state: device.state['/state'] };
  const job = { ...current, state: device.state['/state'] };
  const client = {
    getDevice: async (request) => { calls.push(['getDevice', request]); return device; },
    getDeviceJobs: async (request) => { calls.push(['getDeviceJobs', request]); return { current: job }; },
    sendDeviceCommand: async (request) => { calls.push(['sendDeviceCommand', request]); return { ok: true, command_id: 'cmd-1' }; },
    ...overrides.client,
  };
  return { host: { self: 'driver:panda', client, signal: session.signal }, calls, signal: session.signal, device };
}
function rejects(promise, code) { return assert.rejects(promise, { code, message: code }); }

test('reads a fresh device and host job, requiring the device job id to match', async () => {
  const api = setup();
  const snapshot = await readControls(api.host, printer, api.signal);
  assert.equal(snapshot.phase, 'ready');
  assert.equal(snapshot.jobId, 'task:42');
  assert.deepEqual(api.calls.map(([method]) => method), ['getDevice', 'getDeviceJobs']);
});

test('does not offer actions for idle, unknown, disabled, offline, or missing rights', async () => {
  for (const change of [
    { state: { ...baseState, '/state': 'IDLE', '/bambu/gcode_state': 'IDLE', '/bambu/control_token': null } },
    { state: { ...baseState, '/state': 'FINISHED', '/bambu/gcode_state': 'IDLE', '/bambu/control_token': null } },
    { state: { ...baseState, '/state': 'PRINTING', '/bambu/gcode_state': 'PAUSE' } },
    { state: { ...baseState, '/bambu/controls_enabled': false } },
    { connected: false },
    { verbs: [] },
    { actions: ['observe'] },
  ]) {
    const api = setup({ device: change });
    if (['IDLE', 'FINISHED'].includes(change.state?.['/state'])) assert.equal((await readControls(api.host, printer, api.signal)).phase, 'idle');
    else if (change.verbs) assert.equal((await readControls(api.host, printer, api.signal)).phase, 'noRights');
    else if (change.state?.['/bambu/controls_enabled'] === false) {
      assert.equal((await readControls(api.host, printer, api.signal)).phase, 'disabled');
    } else if (change.state) {
      assert.equal((await readControls(api.host, printer, api.signal)).phase, 'noRights');
    } else if (change.actions) {
      await rejects(readControls(api.host, printer, api.signal), 'controlsUnavailable');
    } else {
      await rejects(readControls(api.host, printer, api.signal), 'controlsUnavailable');
    }
  }
});

test('null or absent full-report alert fields do not mask a fresh control token', async () => {
  for (const clear of [null, undefined]) {
    const api = setup({ device: { state: { ...baseState, '/bambu/print_error': clear, '/bambu/hms': clear } } });
    assert.equal((await readControls(api.host, printer, api.signal)).phase, 'ready');
  }
});

test('blocks the paused AMS mapping fault with its native numeric state and HMS details', async () => {
  const api = setup({ device: { state: { ...baseState, '/state': 'PAUSED', '/bambu/gcode_state': 'PAUSE',
    '/bambu/print_error': 0x07ff8012, '/bambu/hms': [{ attr: 1, code: 2 }] } } });
  const snapshot = await readControls(api.host, printer, api.signal);
  assert.equal(snapshot.phase, 'alert');
  assert.equal(snapshot.alert, 'controlsAmsMappingFailed');
  assert.equal(api.calls.some(([method]) => method === 'getDeviceJobs'), false);
});

test('describes a canceled job and blocks all controls', async () => {
  const api = setup({ device: { state: { ...baseState, '/state': 'ERROR', '/bambu/gcode_state': 'FAILED',
    '/bambu/print_error': 0x0300400c, '/bambu/hms': [] } } });
  const snapshot = await readControls(api.host, printer, api.signal);
  assert.equal(snapshot.phase, 'alert');
  assert.equal(snapshot.alert, 'controlsJobCanceled');
});

test('blocks all controls for a general print error, HMS alert, or malformed alert state', async () => {
  for (const state of [
    { ...baseState, '/bambu/print_error': 1 },
    { ...baseState, '/bambu/hms': [{ code: 1 }] },
    { ...baseState, '/bambu/print_error': '1' },
    { ...baseState, '/bambu/hms': '{}' },
  ]) {
    const api = setup({ device: { state } });
    const snapshot = await readControls(api.host, printer, api.signal);
    assert.equal(snapshot.phase, 'alert');
    assert.equal(snapshot.alert, 'controlsAlert');
    assert.equal(snapshot.available, undefined);
  }
});

test('does not send an injected ready snapshot whose state now has an alert', async () => {
  const api = setup();
  const snapshot = await readControls(api.host, printer, api.signal);
  const stale = { ...snapshot, state: { ...snapshot.state, '/bambu/print_error': 1 },
    token: 'deadbeefdeadbeefdeadbeefdeadbeef' };
  await rejects(sendControl(api.host, stale, 'pause', api.signal), 'controlsUnavailable');
  assert.equal(api.calls.some(([method]) => method === 'sendDeviceCommand'), false);
});

test('pause and stop use exact namespaced verbs and arguments, with stop confirmation', async () => {
  const api = setup();
  const snapshot = await readControls(api.host, printer, api.signal);
  await sendControl(api.host, snapshot, 'pause', api.signal);
  await sendControl(api.host, snapshot, 'stop', api.signal);
  const commands = api.calls.filter(([method]) => method === 'sendDeviceCommand').map(([, request]) => request);
  assert.equal(commands[0].body.verb, 'core.command.pause_print');
  assert.equal(commands[0].body.verb, VERBS.pause);
  assert.equal(commands[0].body.verb.startsWith('com.github.'), false);
  assert.deepEqual(Object.keys(commands[0].body.args).sort(), ['job_id', 'token']);
  assert.equal(commands[0].body.args.job_id, 'task:42');
  assert.match(commands[0].body.key, /^[0-9a-f]{32}$/);
  assert.equal(commands[1].body.verb, VERBS.stop);
  assert.deepEqual(commands[1].body.args, { job_id: 'task:42', token: baseState['/bambu/control_token'], confirm: 'stop' });
  assert.notEqual(commands[0].body.key, commands[1].body.key);
});

test('resume requires PAUSED and PAUSE', async () => {
  const api = setup({ device: { state: { ...baseState, '/state': 'PAUSED', '/bambu/gcode_state': 'PAUSE' }, verbs: [VERBS.resume, VERBS.stop] } });
  const snapshot = await readControls(api.host, printer, api.signal);
  assert.deepEqual(snapshot.available, { resume: true, stop: true });
  await sendControl(api.host, snapshot, 'resume', api.signal);
});

test('rejects stale or ambiguous host job snapshots and never sends', async () => {
  const api = setup({ device: { job: { device_job_id: 'task:99', id: current.id } } });
  assert.equal((await readControls(api.host, printer, api.signal)).phase, 'notReady');
  assert.equal(api.calls.some(([method]) => method === 'sendDeviceCommand'), false);
});

test('requires the summary state and capability epoch data to be current', async () => {
  const stateMismatch = setup({ device: { job: { state: 'PAUSED' } } });
  assert.equal((await readControls(stateMismatch.host, printer, stateMismatch.signal)).phase, 'notReady');
  const missingEpoch = setup({ device: { capability_epoch: undefined } });
  await rejects(readControls(missingEpoch.host, printer, missingEpoch.signal), 'controlsUnavailable');
});

test('does not turn refusal, pending, duplicate, warning, or malformed replies into success', async () => {
  for (const reply of [
    { ok: false, command_id: 'cmd-1' }, { ok: true, command_id: 'cmd-1', pending: true },
    { ok: true, command_id: 'cmd-1', pending: 'true' }, { ok: true, command_id: 'cmd-1', pending: null },
    { ok: true, command_id: 'cmd-1', duplicate: true }, { ok: true, command_id: 'cmd-1', duplicate: 'false' },
    { ok: true, command_id: 'cmd-1', running: true }, { ok: true, command_id: 'cmd-1', warning: 'late' },
    { ok: true },
  ]) {
    const api = setup();
    api.host.client.sendDeviceCommand = async () => reply;
    const snapshot = await readControls(api.host, printer, api.signal);
    await rejects(sendControl(api.host, snapshot, 'pause', api.signal), 'controlsUncertain');
  }
});

test('maps only an explicit refusal code to refused and never retries HTTP failures', async () => {
  const thrown = setup();
  thrown.host.client.sendDeviceCommand = async () => {
    throw Object.assign(new Error('busy'), { code: 'core.printer/COMMAND_REFUSED_WITHOUT_REASON' });
  };
  await rejects(sendControl(thrown.host, await readControls(thrown.host, printer, thrown.signal), 'pause', thrown.signal), 'controlsRefused');
  const result = setup();
  result.host.client.sendDeviceCommand = async () => ({ ok: false, fault_code: 'core.printer/COMMAND_REFUSED_WITHOUT_REASON' });
  await rejects(sendControl(result.host, await readControls(result.host, printer, result.signal), 'pause', result.signal), 'controlsRefused');
  const api = setup();
  let attempts = 0;
  api.host.client.sendDeviceCommand = async () => {
    attempts++;
    throw Object.assign(new Error('transport'), { status: 409, code: 'unexpected.code' });
  };
  const snapshot = await readControls(api.host, printer, api.signal);
  await assert.rejects(sendControl(api.host, snapshot, 'pause', api.signal), { code: 'unexpected.code' });
  assert.equal(attempts, 1);
});

test('bounds a control read and does not retry after timeout', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const slow = Promise.withResolvers();
  const api = setup({ client: { getDevice: () => slow.promise } });
  const result = readControls(api.host, printer, api.signal);
  await settle();
  t.mock.timers.tick(15_000);
  await rejects(result, 'controlsTimeout');
  slow.resolve(api.device);
  assert.equal(api.calls.length, 0);
});

test('checks the signal before posting and never posts after cancellation', async () => {
  const api = setup();
  const snapshot = await readControls(api.host, printer, api.signal);
  const cancelled = new AbortController();
  cancelled.abort();
  await assert.rejects(sendControl(api.host, snapshot, 'pause', cancelled.signal), { name: 'AbortError' });
  assert.equal(api.calls.some(([method]) => method === 'sendDeviceCommand'), false);
});

function stoppedSetup(device = stoppedDevice(), jobs = stoppedJobs()) {
  const api = setup({ client: { getDevice: async () => device, getDeviceJobs: async () => jobs } });
  api.host.self = `driver:${device.driver}`;
  return api;
}

test('accepts a clean stop only with strong job identities and a matching previous record', () => {
  for (const jobId of ['task:2286', 'subtask:2286', 'start:1700000000']) {
    assert.equal(cleanStopped(stoppedDevice(jobId), stoppedJobs(jobId)), true, jobId);
  }
  for (const state of ['ERROR', 'STOPPED']) {
    const device = stoppedDevice();
    const jobs = stoppedJobs();
    device.job.state = state;
    jobs.last.state = state;
    assert.equal(cleanStopped(device, jobs), true, `agreeing ${state}`);
    for (const job of [null, undefined]) {
      assert.equal(cleanStopped({ ...device, job }, jobs), true, `no summary, last ${state}`);
    }
  }
  assert.equal(cleanStopped(stoppedDevice(), { ...stoppedJobs(), current: null }), true);
  for (const jobId of ['task:', 'task:0', 'task: ', 'task: 0', 'task:123 ', 'task:null', 'subtask:0', 'start:',
    '2286', 'other:2286', '0', '',
    null, 2286, `task:${'1'.repeat(128)}`]) {
    assert.equal(cleanStopped(stoppedDevice(jobId), stoppedJobs(jobId)), false, String(jobId));
  }
});

test('rejects every clean stop with missing or contradictory evidence', async () => {
  for (const [name, mutate] of stoppedMutations) {
    const device = stoppedDevice();
    const jobs = stoppedJobs();
    mutate(device, jobs);
    assert.equal(cleanStopped(device, jobs), false, name);
    const api = stoppedSetup(device, jobs);
    const snapshot = await readControls(api.host, printer, api.signal);
    assert.notEqual(snapshot.phase, 'stopped', name);
    assert.equal(snapshot.available, undefined, name);
  }
  for (const jobs of [null, undefined, []]) assert.equal(cleanStopped(stoppedDevice(), jobs), false);
});

test('a verified clean stop offers guidance but no print actions, and no command', async () => {
  const api = stoppedSetup();
  const snapshot = await readControls(api.host, printer, api.signal);
  assert.equal(snapshot.phase, 'stopped');
  assert.equal(snapshot.available, undefined);
  await rejects(sendControl(api.host, snapshot, 'stop', api.signal), 'controlsUnavailable');
  assert.equal(api.calls.some(([method]) => method === 'sendDeviceCommand'), false);
});

test('a stopped printer keeps the disabled, alert and cancellation gates', async () => {
  const disabled = stoppedDevice();
  disabled.state['/bambu/controls_enabled'] = false;
  let api = stoppedSetup(disabled);
  assert.equal((await readControls(api.host, printer, api.signal)).phase, 'disabled');
  const canceled = stoppedDevice();
  Object.assign(canceled.state, { '/state': 'ERROR', '/bambu/print_error': 0x0300400c });
  api = stoppedSetup(canceled);
  assert.equal((await readControls(api.host, printer, api.signal)).alert, 'controlsJobCanceled');
});

test('the lens notice still blocks every control of an active job', async () => {
  for (const [state, gcode] of [['PRINTING', 'RUNNING'], ['PAUSED', 'PAUSE']]) {
    const api = setup({ device: { firmware: '01.12.01.00', state: { ...baseState, '/state': state,
      '/bambu/gcode_state': gcode, '/bambu/hms': [{ attr: 201326848, code: 65540 }] } } });
    const snapshot = await readControls(api.host, printer, api.signal);
    assert.equal(snapshot.phase, 'alert');
    assert.equal(snapshot.available, undefined);
    for (const action of ['pause', 'resume', 'stop']) {
      await rejects(sendControl(api.host, { ...snapshot, phase: 'ready', alert: undefined,
        available: { [action]: true } }, action, api.signal), 'controlsUnavailable');
    }
    assert.equal(api.calls.some(([method]) => method === 'sendDeviceCommand'), false);
  }
});

test('controls are outdated once the device, job, state or token they were read from changes', async () => {
  const { host, device } = setup();
  const snapshot = await readControls(host, printer);
  assert.equal(snapshot.phase, 'ready');
  const report = (state, more = {}) => ({ ...device, ...more, state: { ...device.state, ...state } });
  assert.equal(controlsOutdated(snapshot, device), false);
  assert.equal(controlsOutdated(snapshot, report({ '/job/progress': 50 })), false);
  // A fleet row that doesn't carry a field says nothing about it.
  assert.equal(controlsOutdated(snapshot, report({ '/bambu/control_token': undefined,
    '/bambu/gcode_state': undefined }, { capability_epoch: undefined, job: undefined })), false);
  for (const changed of [report({ '/job/id': 'task:43' }), report({ '/job/id': undefined }),
    report({ '/state': 'PAUSED' }), report({ '/bambu/gcode_state': 'PAUSE' }),
    report({ '/bambu/control_token': 'f'.repeat(32) }), report({ '/bambu/control_token': null }),
    report({}, { capability_epoch: 2 }), report({}, { connected: false }), report({}, { retired: true }),
    report({}, { id: 'another' }), report({}, { job: { ...device.job, id: 'another' } })]) {
    assert.equal(controlsOutdated(snapshot, changed), true);
  }
  assert.equal(controlsOutdated(null, device), false);
  assert.equal(controlsOutdated(snapshot, null), false);
});
