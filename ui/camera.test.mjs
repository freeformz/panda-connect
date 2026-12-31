import assert from 'node:assert/strict';
import { setImmediate as settle } from 'node:timers/promises';
import test from 'node:test';
import { cameraEnabled, cameraSupport, playCamera, resolveNativeCamera } from './camera.js';

const id = '12222222-3333-4444-8555-666666666666';
const media = 'application/vnd.panda.camera+json';
const namespace = 'com.example.panda';

// Synthetic Annex B: SPS, PPS and the first bytes of a slice. None of it is real video.
const annexB = (...nals) => Buffer.from(nals.flatMap(nal => [0, 0, 0, 1, ...nal])).toString('base64');
const keyData = (level = 0x1f) => annexB([0x67, 0x64, 0x00, level], [0x68, 0xee], [0x65, 0x88]);
const delta = annexB([0x41, 0x9a]);
const key = (timestamp = 0, data = keyData()) => ({ data, timestamp, key: true });
const frameUnit = (timestamp, data = delta) => ({ data, timestamp, key: false });
const reply = (after, units = [], more = {}) => ({ epoch: 'e_1-A', after, reset: false, units, ...more });
const respond = (body, headers = {}) => new Response(typeof body === 'string' ? body : JSON.stringify(body), {
  headers: { 'Content-Type': media, 'Cache-Control': 'no-store', ...headers },
});
const refused = (status, code) => () => {
  throw Object.assign(new Error('sensitive'), { status, code, body: { detail: 'sensitive' } });
};
const rejects = (promise, code) => assert.rejects(promise, { name: 'Error', code, message: code });
const aborted = promise => assert.rejects(promise, { name: 'AbortError' });

// Fake WebCodecs, canvas and page events. Each decoded chunk outputs one frame unless `hold` or `broken` says not.
function browser(t, options = {}) {
  const decoders = [], frames = [], drawn = [], chunks = [];
  const page = Object.assign(new EventTarget(), { hidden: false });
  const window = new EventTarget();
  class VideoDecoder {
    static async isConfigSupported(config) {
      return { supported: options.supported ?? true, config };
    }
    constructor(callbacks) {
      Object.assign(this, { callbacks, state: 'unconfigured', decodeQueueSize: 0, configs: [] });
      decoders.push(this);
    }
    configure(config) {
      this.configs.push(config);
      this.state = 'configured';
    }
    decode(chunk) {
      assert.equal(this.state, 'configured');
      if (options.broken === 'throw') throw new Error('sensitive');
      chunks.push(chunk);
      if (options.broken === 'error') return this.callbacks.error(new Error('sensitive'));
      if (options.hold) return void this.decodeQueueSize++;
      this.emit();
    }
    emit(width = 1280, height = 720) {
      const frame = { displayWidth: width, displayHeight: height, closed: 0, close() { this.closed++; } };
      frames.push(frame);
      this.callbacks.output(frame);
      return frame;
    }
    close() {
      assert.notEqual(this.state, 'closed');
      this.state = 'closed';
    }
  }
  class EncodedVideoChunk {
    constructor(init) {
      Object.assign(this, init);
    }
  }
  const globals = {
    VideoDecoder, EncodedVideoChunk, document: page,
    addEventListener: window.addEventListener.bind(window),
    removeEventListener: window.removeEventListener.bind(window),
  };
  const saved = Object.keys(globals).map(name => [name, Object.getOwnPropertyDescriptor(globalThis, name)]);
  for (const [name, value] of Object.entries(globals)) {
    Object.defineProperty(globalThis, name, { value, configurable: true, writable: true });
  }
  t.after(() => {
    for (const [name, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, name, descriptor);
      else delete globalThis[name];
    }
  });
  const canvas = { width: 0, height: 0, getContext: () => ({ drawImage: frame => drawn.push(frame) }) };
  return { decoders, frames, drawn, chunks, page, window, canvas };
}

// Answers are consumed in order; after them, empty batches that keep the last cursor.
function connect(answers = []) {
  const calls = [];
  const session = new AbortController();
  let last = reply(0);
  const host = {
    namespace, signal: session.signal,
    client: { transport: { async call(operation, request, signal) {
      assert.ok(signal instanceof AbortSignal && !signal.aborted);
      calls.push({ operation, request, signal });
      let answer = answers.length ? answers.shift() : { ...last, reset: false, units: [] };
      if (typeof answer === 'function') answer = await answer();
      if (answer instanceof Response) return answer;
      last = answer;
      return respond(answer);
    } } },
  };
  return { host, calls, session };
}

function start(t, answers, options, camera) {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const fake = browser(t, options);
  const api = connect(answers);
  const controller = new AbortController();
  const live = [];
  const result = playCamera(api.host, id, fake.canvas, controller.signal, shown => live.push(shown), camera);
  result.catch(() => {});
  return { ...fake, ...api, controller, live, result };
}

async function advance(t, milliseconds, step = 10) {
  for (let elapsed = 0; elapsed < milliseconds; elapsed += step) {
    await settle();
    t.mock.timers.tick(step);
  }
  await settle();
}

test('native metadata and stream requests carry the exact camera query', async t => {
  const { host, calls } = connect([{ enabled: true }]);
  assert.equal(await cameraEnabled(host, id, new AbortController().signal, 'x1c-synthetic'), true);
  assert.deepEqual(calls[0].request.query, { camera: 'x1c-synthetic' });

  const run = start(t, [reply(1, [key()])], undefined, 'x1c-synthetic');
  await advance(t, 300);
  assert.deepEqual(run.calls[0].request.query, { camera: 'x1c-synthetic', start: 1 });
  run.controller.abort();
  await aborted(run.result);
});

test('native camera resolution requires one exact serving declaration and canonical device id', () => {
  const item = {
    name: 'x1c-synthetic', type: `${namespace}/x1c`, serving: true, device_id: id,
  };
  assert.deepEqual(resolveNativeCamera(item.name, namespace, { items: [item] }), item);
  for (const items of [[], [item, item], [{ ...item, serving: false }], [{ ...item, type: 'other' }],
    [{ ...item, device_id: '../bad' }]]) {
    assert.throws(() => resolveNativeCamera(item.name, namespace, { items }), { code: 'nativeCameraUnavailable' });
  }
});

test('metadata is one explicit-media GET without a query, and only a boolean turns the camera on', async () => {
  for (const enabled of [true, false]) {
    const { host, calls } = connect([{ enabled }]);
    assert.equal(await cameraEnabled(host, id, new AbortController().signal), enabled);
    assert.equal(calls.length, 1);
    const [{ operation, request }] = calls;
    // Lower case keeps the host transport from repeating a failed request; fetch normalizes it to GET.
    assert.deepEqual(operation, {
      id: 'pandaCamera', method: 'get', path: '/api/v1/modules/{namespace}/camera/{device}', response: 'raw',
      anonymous: false,
    });
    assert.deepEqual(request.path, { namespace, device: id });
    assert.equal(request.query, undefined);
    assert.deepEqual(request.header, { Accept: media, 'Cache-Control': 'no-cache, no-store' });
  }
  for (const [answer, code] of [
    [{ enabled: 'true' }, 'cameraFailed'], [null, 'cameraFailed'], [refused(403), 'cameraForbidden'],
    [respond({ enabled: true }, { 'Content-Type': 'application/json' }), 'cameraFailed'],
    [respond('<html>'), 'cameraFailed'], [() => { throw new TypeError('sensitive'); }, 'cameraFailed'],
  ]) await rejects(cameraEnabled(connect([answer]).host, id, new AbortController().signal), code);
  const { host, calls } = connect();
  const { signal } = new AbortController();
  await rejects(cameraEnabled(host, id.toUpperCase().replace('1', '../'), signal), 'cameraFailed');
  assert.equal(calls.length, 0);
});

test('metadata is cancelled by its signal or the session, and times out without a second request', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  for (const cause of ['controller', 'session', 'deadline']) {
    const slow = Promise.withResolvers();
    const api = connect([() => slow.promise]);
    const controller = new AbortController();
    const result = cameraEnabled(api.host, id, controller.signal);
    result.catch(() => {});
    await settle();
    if (cause === 'controller') controller.abort();
    else if (cause === 'session') api.session.abort();
    else t.mock.timers.tick(10_000);
    await (cause === 'deadline' ? rejects(result, 'cameraTimeout') : aborted(result));
    assert.ok(api.calls[0].signal.aborted);
    assert.equal(api.calls.length, 1);
    slow.resolve({ enabled: true });
  }
});

test('WebCodecs is required; an insecure page is told apart and nothing is requested', async t => {
  const { host, calls } = connect();
  const canvas = {};
  assert.equal(cameraSupport(), 'cameraUnsupported');
  await rejects(playCamera(host, id, canvas, new AbortController().signal), 'cameraUnsupported');
  Object.defineProperty(globalThis, 'isSecureContext', { value: false, configurable: true });
  t.after(() => delete globalThis.isSecureContext);
  await rejects(playCamera(host, id, canvas, new AbortController().signal), 'cameraInsecure');
  assert.equal(calls.length, 0);
  browser(t);
  assert.equal(cameraSupport(), '');
});

test('plays from an explicit start, follows the cursor, draws and closes every frame', async t => {
  const run = start(t, [
    reply(0), reply(2, [key(9000), frameUnit(12000)]), reply(3, [frameUnit(15000)]), reply(3),
  ]);
  await advance(t, 1000);
  assert.deepEqual(run.calls.slice(0, 4).map(call => call.request.query), [
    { start: 1 }, { epoch: 'e_1-A', after: 0 }, { epoch: 'e_1-A', after: 2 }, { epoch: 'e_1-A', after: 3 },
  ]);
  assert.equal(run.decoders.length, 1);
  assert.deepEqual(run.decoders[0].configs, [{ codec: 'avc1.64001F', optimizeForLatency: true }]);
  assert.deepEqual(run.chunks.map(chunk => [chunk.type, chunk.timestamp]), [
    ['key', 0], ['delta', 33333], ['delta', 66667],
  ]);
  assert.deepEqual(Buffer.from(run.chunks[0].data).toString('base64'), keyData());
  assert.equal(run.drawn.length, 3);
  assert.ok(run.frames.every(frame => frame.closed === 1));
  assert.deepEqual([run.canvas.width, run.canvas.height], [1280, 720]);
  assert.deepEqual(run.live, [true]);

  run.controller.abort();
  // Cleanup is synchronous: nothing waits for the loop to unwind.
  assert.deepEqual([run.canvas.width, run.canvas.height, run.decoders[0].state], [0, 0, 'closed']);
  assert.deepEqual(run.live, [true, false]);
  const late = run.decoders[0].emit();
  assert.equal(late.closed, 1);
  assert.equal(run.drawn.length, 3);
  await aborted(run.result);
  const count = run.calls.length;
  await advance(t, 30_000, 500);
  assert.equal(run.calls.length, count);
});

test('only one request is outstanding, and the next starts after a pause', async t => {
  const slow = Promise.withResolvers();
  const run = start(t, [reply(0), () => slow.promise]);
  await advance(t, 170);
  assert.equal(run.calls.length, 1);
  await advance(t, 20);
  assert.equal(run.calls.length, 2);
  await advance(t, 5000);
  assert.equal(run.calls.length, 2);
  slow.resolve(reply(0));
  await advance(t, 170);
  assert.equal(run.calls.length, 2);
  await advance(t, 30);
  assert.equal(run.calls.length, 3);
  run.controller.abort();
  await aborted(run.result);
});

test('timestamps run on across the 32-bit wrap', async t => {
  const run = start(t, [reply(3, [key(0xffffffff - 2999), frameUnit(0), frameUnit(3000)])]);
  await advance(t, 300);
  assert.deepEqual(run.chunks.map(chunk => chunk.timestamp), [0, 33333, 66667]);
  run.controller.abort();
  await aborted(run.result);
});

test('a reset blanks the picture, replaces the decoder and requires parameter sets again', async t => {
  const run = start(t, [
    reply(1, [key(500)]), reply(9, [], { reset: true }), reply(10, [key(90, keyData(0x28))]),
  ]);
  await advance(t, 250);
  assert.equal(run.decoders[0].state, 'closed');
  assert.equal(run.canvas.width, 0);
  await advance(t, 600);
  assert.equal(run.decoders.length, 2);
  assert.equal(run.decoders[1].configs[0].codec, 'avc1.640028');
  assert.deepEqual(run.chunks.map(chunk => chunk.timestamp), [0, 0]);
  assert.deepEqual(run.calls[2].request.query, { epoch: 'e_1-A', after: 9 });
  assert.deepEqual(run.live, [true, false, true]);
  run.controller.abort();
  await aborted(run.result);
});

test('a new SPS on a later key reconfigures the same decoder', async t => {
  const run = start(t, [reply(3, [key(0), key(1, keyData()), key(2, keyData(0x2a))])]);
  await advance(t, 300);
  assert.deepEqual(run.decoders[0].configs.map(config => config.codec), ['avc1.64001F', 'avc1.64002A']);
  assert.equal(run.decoders.length, 1);
  run.controller.abort();
  await aborted(run.result);
});

test('a start or reset without a self-contained key unit is refused', async t => {
  const bare = annexB([0x65, 0x88]);
  const noPPS = annexB([0x67, 0x64, 0x00, 0x1f], [0x65, 0x88]);
  t.mock.timers.enable({ apis: ['setTimeout'] });
  browser(t);
  for (const answers of [
    [reply(1, [frameUnit(0, keyData())])], [reply(1, [key(0, bare)])], [reply(1, [key(0, noPPS)])],
    [reply(1, [key(0)]), reply(2, [frameUnit(1)], { reset: true })],
  ]) {
    const { host, calls } = connect(answers);
    const count = answers.length;
    const canvas = { width: 0, height: 0, getContext: () => ({ drawImage() {} }) };
    const result = rejects(playCamera(host, id, canvas, new AbortController().signal), 'cameraDecode');
    await advance(t, 600);
    await result;
    assert.equal(calls.length, count);
    assert.equal(canvas.width, 0);
  }
});

test('refusals map to fixed codes, end playback and are never retried', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const fake = browser(t);
  for (const [status, code] of [
    [400, 'cameraFailed'], [406, 'cameraFailed'], [401, 'cameraForbidden'], [403, 'cameraForbidden'],
    [404, 'cameraForbidden'], [409, 'cameraExpired'], [429, 'cameraBusy'], [502, 'cameraOffline'],
    [503, 'cameraOffline'],
    [undefined, 'cameraFailed'],
  ]) {
    const { host, calls } = connect([reply(1, [key()]), refused(status)]);
    const result = rejects(playCamera(host, id, fake.canvas, new AbortController().signal), code);
    await advance(t, 600);
    await result;
    assert.equal(calls.length, 2);
    assert.equal(fake.canvas.width, 0);
    assert.equal(fake.decoders.at(-1).state, 'closed');
  }
});

test('only the camera\u2019s own 502 problem is a trust failure', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const fake = browser(t);
  const trust = 'panda.camera/TRUST_REFUSED';
  for (const [status, problem, code] of [
    [502, trust, 'cameraTrust'], [502, undefined, 'cameraOffline'], [502, 'core.server/INTERNAL', 'cameraOffline'],
    [503, trust, 'cameraOffline'], [undefined, trust, 'cameraFailed'],
  ]) {
    const { host, calls } = connect([refused(status, problem)]);
    const result = rejects(playCamera(host, id, fake.canvas, new AbortController().signal), code);
    await advance(t, 600);
    await result;
    assert.equal(calls.length, 1);
  }
});

test('refuses malformed, oversized or out-of-order replies before decoding any of them', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const fake = browser(t);
  const huge = Buffer.alloc((256 << 10) + 1).toString('base64');
  const first = reply(5);
  const bad = [
    reply(5, [], { epoch: '' }), reply(5, [], { epoch: 'a.b' }), reply(5, [], { epoch: 'a'.repeat(65) }),
    reply(-1), reply(Number.MAX_SAFE_INTEGER + 1), reply(5, [], { reset: 0 }), reply(5, {}),
    reply(38, Array(33).fill(key())),
    ...[
      null, { ...key(), data: '' }, { ...key(), data: 'AAA' }, { ...key(), data: 'AA-_' }, { ...key(), data: 'A===' },
      { ...key(), data: 5 }, { ...key(), timestamp: -1 }, { ...key(), timestamp: 2 ** 32 }, { ...key(), key: 1 },
    ].map(unit => reply(6, [key(), unit])),
    reply(7, [key(0, huge), key(1, huge)]),
  ].map(answer => [answer]);
  // A play never switches streams or moves back, even on a reset. Units must advance the cursor.
  for (const reset of [false, true]) {
    bad.push([first, reply(6, [], { epoch: 'other', reset })], [first, reply(4, [], { reset })]);
  }
  bad.push([first, reply(5, [key()])]);
  bad.push([respond(reply(1), { 'Content-Type': `${media}; charset=utf-8` })]);
  bad.push([respond(reply(1), { 'Content-Length': String(740 << 10) })]);
  bad.push([respond(' '.repeat(740 << 10))], [respond('{')], [new Response(null, { status: 204 })]);
  for (const answers of bad) {
    const count = answers.length;
    const { host, calls } = connect(answers);
    const result = rejects(playCamera(host, id, fake.canvas, new AbortController().signal), 'cameraFailed');
    await advance(t, 600, 100);
    await result;
    assert.equal(calls.length, count);
  }
  assert.equal(fake.chunks.length, 0);
});

test('accepts the largest batch the contract allows', async t => {
  const big = Buffer.concat([Buffer.from(keyData(), 'base64'), Buffer.alloc(512 << 10)]).subarray(0, 512 << 10);
  const run = start(t, [reply(1, [key(0, big.toString('base64'))])]);
  await advance(t, 300);
  assert.equal(run.chunks[0].data.length, 512 << 10);
  run.controller.abort();
  await aborted(run.result);
});

test('decoder errors, unsupported codecs and bad frames stop playback with no stale picture', async t => {
  for (const [options, code] of [
    [{ broken: 'error' }, 'cameraDecode'], [{ broken: 'throw' }, 'cameraDecode'],
    [{ supported: false }, 'cameraUnsupported'],
  ]) {
    await t.test(code, async t => {
      const run = start(t, [reply(1, [key()])], options);
      await advance(t, 400);
      await rejects(run.result, code);
      assert.equal(run.canvas.width, 0);
      assert.ok(run.decoders.every(decoder => decoder.state === 'closed'));
      assert.equal(run.calls.length, 1);
    });
  }
  for (const fault of ['error', 'size']) {
    await t.test(fault, async t => {
      const run = start(t, [reply(1, [key()])]);
      await advance(t, 300);
      if (fault === 'error') run.decoders[0].callbacks.error(new Error('sensitive'));
      else assert.equal(run.decoders[0].emit(8000, 8000).closed, 1);
      assert.equal(run.canvas.width, 0);
      await rejects(run.result, 'cameraDecode');
      assert.equal(run.decoders[0].state, 'closed');
    });
  }
});

test('bounds the decoder backlog and gives up on a decoder that never drains', async t => {
  const units = Array.from({ length: 31 }, (_, i) => frameUnit(i + 1));
  const run = start(t, [reply(32, [key(), ...units])], { hold: true });
  await advance(t, 1000);
  assert.equal(run.chunks.length, 8);
  assert.equal(run.calls.length, 1);
  await advance(t, 15_000, 100);
  await rejects(run.result, 'cameraTimeout');
  assert.equal(run.decoders[0].state, 'closed');
});

test('times out on a camera that never starts, a stalled picture and a silent request', async t => {
  await t.test('never starts', async t => {
    const run = start(t, []);
    await advance(t, 14_900, 100);
    assert.ok(run.calls.length > 30);
    await advance(t, 200, 100);
    await rejects(run.result, 'cameraTimeout');
  });
  await t.test('stall', async t => {
    const run = start(t, [reply(1, [key()])]);
    await advance(t, 7900, 100);
    assert.equal(run.canvas.width, 1280);
    await advance(t, 200, 100);
    await rejects(run.result, 'cameraTimeout');
    assert.equal(run.canvas.width, 0);
  });
  await t.test('request', async t => {
    const run = start(t, [() => new Promise(() => {})]);
    await advance(t, 10_100, 100);
    await rejects(run.result, 'cameraTimeout');
    assert.ok(run.calls[0].signal.aborted);
    assert.equal(run.calls.length, 1);
  });
});

test('page hide or leave, offline, stop and sign-out abort the network and clear up', async t => {
  for (const cause of ['visibilitychange', 'pagehide', 'offline', 'stop', 'session']) {
    await t.test(cause, async t => {
      const run = start(t, [reply(1, [key()]), () => new Promise(() => {})]);
      await advance(t, 500);
      assert.equal(run.canvas.width, 1280);
      assert.equal(run.calls.length, 2);
      if (cause === 'visibilitychange') {
        run.page.dispatchEvent(new Event(cause)); // Still visible: keep going.
        assert.equal(run.canvas.width, 1280);
        run.page.hidden = true;
        run.page.dispatchEvent(new Event(cause));
      } else if (cause === 'stop') run.controller.abort();
      else if (cause === 'session') run.session.abort();
      else run.window.dispatchEvent(new Event(cause));
      assert.ok(run.calls[1].signal.aborted);
      assert.deepEqual([run.canvas.width, run.canvas.height, run.decoders[0].state], [0, 0, 'closed']);
      await aborted(run.result);
      await advance(t, 1000, 100);
      assert.equal(run.calls.length, 2);
    });
  }
});

test('a hidden page or an already stopped signal never contacts the camera', async t => {
  const fake = browser(t);
  const { host, calls } = connect();
  const controller = new AbortController();
  controller.abort();
  await aborted(playCamera(host, id, fake.canvas, controller.signal));
  fake.page.hidden = true;
  await aborted(playCamera(host, id, fake.canvas, new AbortController().signal));
  assert.equal(calls.length, 0);
});

test('cancelling mid-body cancels the stream', async t => {
  let cancellations = 0;
  const body = new ReadableStream({ cancel: () => void cancellations++ });
  const run = start(t, [new Response(body, { headers: { 'Content-Type': media } })]);
  await settle();
  run.controller.abort();
  await aborted(run.result);
  await settle();
  assert.equal(cancellations, 1);
});
