// Chamber camera through the stock host's session transport: opt-in metadata, paced polling and WebCodecs decoding.
// Nothing here reads storage, and no server text, frame data or identifier reaches an error.

const mediaType = 'application/vnd.panda.camera+json';
const header = { Accept: mediaType, 'Cache-Control': 'no-cache, no-store' };
// The host transport repeats a request after a network failure when its method is in an upper-case idempotent list.
// Fetch still sends "get" as GET, so lower case keeps each request to one attempt. A failed poll is never repeated.
const operation = {
  id: 'pandaCamera', method: 'get', path: '/api/v1/modules/{namespace}/camera/{device}', response: 'raw',
  anonymous: false,
};

const maxResponse = 740 << 10; // Exclusive.
const maxData = 512 << 10; // Decoded bytes in one response.
const maxUnits = 32;
const maxQueue = 8;
const maxSide = 4096;
const pace = 180;
const requestTimeout = 10_000;
const startTimeout = 15_000; // Until the first picture, also after a reset.
const stallTimeout = 8_000; // Between pictures.

const problems = {
  401: 'cameraForbidden', 403: 'cameraForbidden', 404: 'cameraForbidden', 409: 'cameraExpired', 429: 'cameraBusy',
  502: 'cameraOffline', 503: 'cameraOffline',
};

class CameraError extends Error {
  constructor(code) {
    super(code);
    this.code = code;
  }
}

function fail(code = 'cameraFailed') {
  throw new CameraError(code);
}

const cancelled = () => new DOMException('Cancelled', 'AbortError');

const validId = id => typeof id === 'string'
  && /^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$/.test(id);

// Settle with the work, or reject as soon as the signal aborts.
async function until(signal, work) {
  let abort;
  const aborted = new Promise((_, reject) => {
    abort = () => reject(cancelled());
    if (signal.aborted) abort();
    else signal.addEventListener('abort', abort, { once: true });
  });
  try {
    return await Promise.race([work, aborted]);
  } finally {
    signal.removeEventListener('abort', abort);
  }
}

function sleep(milliseconds, signal) {
  let timer;
  const elapsed = new Promise(resolve => timer = setTimeout(resolve, milliseconds));
  return until(signal, elapsed).finally(() => clearTimeout(timer));
}

async function json(response, signal) {
  const discard = () => response.body?.cancel().catch(() => {});
  if (signal.aborted || response.status !== 200 || response.redirected
      || response.headers.get('Content-Type') !== mediaType
      || Number(response.headers.get('Content-Length')) >= maxResponse) {
    discard();
    fail();
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder('utf-8', { fatal: true });
  let text = '';
  let length = 0;
  try {
    for (;;) {
      const { value, done } = await until(signal, reader.read());
      if (done) break;
      length += value.length;
      if (length >= maxResponse) fail();
      text += decoder.decode(value, { stream: true });
    }
    return JSON.parse(text + decoder.decode());
  } finally {
    reader.cancel().catch(() => {});
  }
}

// One bounded request. The transport sets no deadline of its own on a raw response.
async function get(host, printerId, query, stop, camera) {
  stop.throwIfAborted();
  const deadline = new AbortController();
  const signal = AbortSignal.any([stop, deadline.signal]);
  const timer = setTimeout(() => deadline.abort(), requestTimeout);
  try {
    const requestQuery = camera === undefined ? query : { ...(query ?? {}), camera };
    const request = { path: { namespace: host.namespace, device: printerId }, query: requestQuery, header };
    const answer = host.client.transport.call(operation, request, signal).then(response => json(response, signal));
    return await until(signal, answer);
  } catch (error) {
    if (stop.aborted) throw cancelled();
    if (deadline.signal.aborted) fail('cameraTimeout');
    if (error instanceof CameraError) throw error;
    // A proxy or the host also answers 502. Only the module's own problem code says the camera isn't trusted.
    if (error?.status === 502 && error.code === 'panda.camera/TRUST_REFUSED') fail('cameraTrust');
    fail(Object.hasOwn(problems, error?.status) ? problems[error.status] : 'cameraFailed');
  } finally {
    clearTimeout(timer);
    deadline.abort(); // Also closes a body that was rejected before it was consumed.
  }
}

/** Whether the camera is turned on for an authorized printer. This request never contacts the camera. */
export async function cameraEnabled(host, printerId, signal, camera) {
  if (!validId(printerId)) fail();
  const reply = await get(host, printerId, undefined, AbortSignal.any([signal, host.signal].filter(Boolean)), camera);
  if (typeof reply?.enabled !== 'boolean') fail();
  return reply.enabled;
}

const cameraName = value => typeof value === 'string' && value.length > 0 && value.length <= 255;

/** Resolves one exact core camera declaration for the native X1 Carbon view. */
export function resolveNativeCamera(name, namespace, answer) {
  if (!cameraName(name) || typeof namespace !== 'string' || !namespace || !Array.isArray(answer?.items)) {
    fail('nativeCameraUnavailable');
  }
  const matches = answer.items.filter(item => item?.name === name);
  if (matches.length !== 1) fail('nativeCameraUnavailable');
  const [item] = matches;
  if (item.type !== `${namespace}/x1c` || item.serving !== true || !validId(item.device_id)) {
    fail('nativeCameraUnavailable');
  }
  return { name: item.name, type: item.type, serving: item.serving, device_id: item.device_id };
}

/** Why this page cannot decode video, or an empty string. Browsers expose WebCodecs to secure contexts only. */
export function cameraSupport() {
  if (typeof globalThis.VideoDecoder === 'function' && typeof globalThis.EncodedVideoChunk === 'function') return '';
  return globalThis.isSecureContext === false ? 'cameraInsecure' : 'cameraUnsupported';
}

// Check a whole batch before any of it is decoded. Base64 is only expanded one unit at a time, later.
function batch(reply, sent) {
  const { epoch, after, reset, units } = reply ?? {};
  if (typeof epoch !== 'string' || !/^[A-Za-z0-9_-]{1,64}$/.test(epoch) || !Number.isSafeInteger(after) || after < 0
      || typeof reset !== 'boolean' || !Array.isArray(units) || units.length > maxUnits) fail();
  // One play follows one stream, reset or not: the epoch stays and the cursor never moves back.
  if (sent && (epoch !== sent.epoch || after < sent.after || (!reset && units.length && after === sent.after))) fail();
  let total = 0;
  for (const unit of units) {
    const { data, timestamp, key } = unit ?? {};
    if (typeof data !== 'string' || !data || data.length % 4 || !/^[A-Za-z0-9+/]+={0,2}$/.test(data)
        || !Number.isInteger(timestamp) || timestamp < 0 || timestamp > 0xffffffff || typeof key !== 'boolean') fail();
    total += data.length / 4 * 3 - (data.endsWith('==') ? 2 : data.endsWith('=') ? 1 : 0);
    if (total > maxData) fail();
  }
  return { epoch, after, reset, units };
}

function bytes(data) {
  const binary = atob(data);
  const result = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) result[i] = binary.charCodeAt(i);
  return result;
}

// The codec string holds the SPS's profile, constraint and level bytes. A usable start also carries a PPS.
function codecOf(unit) {
  let codec;
  let pps = false;
  for (let i = 0; i + 3 < unit.length; i++) {
    if (unit[i] || unit[i + 1] || unit[i + 2] !== 1) continue;
    const type = unit[i + 3] & 0x1f;
    if (type === 1 || type === 5) break; // Parameter sets precede the slices.
    if (type === 7 && i + 6 < unit.length) {
      const profile = [...unit.subarray(i + 4, i + 7)].map(byte => byte.toString(16).padStart(2, '0'));
      codec = `avc1.${profile.join('').toUpperCase()}`;
    } else if (type === 8) pps = true;
  }
  return pps ? codec : undefined;
}

/**
 * Plays into the canvas until the signal or the host aborts, the page is hidden or left, or something fails. Always
 * rejects: with an AbortError when stopped, else with a coded error. `onlive` reports whether a picture is shown.
 */
export async function playCamera(host, printerId, canvas, signal, onlive = () => {}, camera) {
  const missing = cameraSupport();
  if (missing) fail(missing);
  if (!validId(printerId)) fail();

  const ended = new AbortController(); // Decoder failures, stalls and leaving the page.
  const stop = AbortSignal.any([signal, host.signal, ended.signal].filter(Boolean));
  let decoder;
  let codec;
  let watchdog;
  let live = false;

  function close() {
    const current = decoder;
    decoder = codec = undefined;
    if (current && current.state !== 'closed') current.close();
    canvas.width = canvas.height = 0;
    if (live) {
      live = false;
      onlive(false);
    }
  }

  function watch(milliseconds) {
    clearTimeout(watchdog);
    watchdog = setTimeout(() => ended.abort('cameraTimeout'), milliseconds);
  }

  function open() {
    const current = new VideoDecoder({
      output(frame) {
        try {
          if (current !== decoder || stop.aborted) return;
          const { displayWidth: width, displayHeight: height } = frame;
          if (!(width > 0 && height > 0 && width <= maxSide && height <= maxSide)) fail();
          // Assigning either side clears the canvas, so only do it for a new size.
          if (canvas.width !== width) canvas.width = width;
          if (canvas.height !== height) canvas.height = height;
          canvas.getContext('2d').drawImage(frame, 0, 0, width, height);
          watch(stallTimeout);
          if (!live) {
            live = true;
            onlive(true);
          }
        } catch {
          ended.abort('cameraDecode');
        } finally {
          frame.close();
        }
      },
      error() {
        if (current === decoder) ended.abort('cameraDecode');
      },
    });
    decoder = current;
  }

  async function configure(next) {
    const config = { codec: next, optimizeForLatency: true };
    const { supported } = await until(stop, VideoDecoder.isConfigSupported(config));
    if (!supported) fail('cameraUnsupported');
    stop.throwIfAborted();
    if (!decoder) open();
    decoder.configure(config);
    codec = next;
  }

  const leave = () => ended.abort();
  const visibility = () => {
    if (globalThis.document.hidden) leave();
  };
  function cleanup() {
    clearTimeout(watchdog);
    globalThis.document?.removeEventListener('visibilitychange', visibility);
    globalThis.removeEventListener?.('pagehide', leave);
    globalThis.removeEventListener?.('offline', leave);
    close();
  }

  try {
    stop.throwIfAborted();
    // Cleanup runs synchronously with the abort: no picture outlives a stop.
    stop.addEventListener('abort', cleanup, { once: true });
    globalThis.document?.addEventListener('visibilitychange', visibility);
    globalThis.addEventListener?.('pagehide', leave);
    globalThis.addEventListener?.('offline', leave);
    if (globalThis.document?.hidden) leave();
    close();
    watch(startTimeout);

    let cursor;
    let needKey = true;
    let stamp;
    let clock;
    for (;;) {
      const reply = batch(await get(host, printerId, cursor ?? { start: 1 }, stop, camera), cursor);
      if (reply.reset && cursor) {
        close();
        needKey = true;
        watch(startTimeout);
      }
      cursor = { epoch: reply.epoch, after: reply.after };
      if (!reply.units.length) await sleep(pace, stop);
      // Spread a batch over the pause before the next request, so it doesn't all draw at once.
      const gap = pace / reply.units.length;
      for (const { data, timestamp, key } of reply.units) {
        const unit = bytes(data);
        if (needKey && !key) fail('cameraDecode');
        if (key) {
          const next = codecOf(unit);
          if (needKey && !next) fail('cameraDecode');
          if (next && next !== codec) await configure(next);
        }
        if (needKey) {
          needKey = false;
          stamp = timestamp;
          clock = 0;
        }
        // 90 kHz, wrapping at 2^32. The signed 32-bit difference carries across the wrap.
        clock += (timestamp - stamp) | 0;
        stamp = timestamp;
        // A decoder that stops draining the queue is ended by the watchdog.
        while (decoder.decodeQueueSize >= maxQueue) await sleep(10, stop);
        stop.throwIfAborted();
        const chunk = { type: key ? 'key' : 'delta', timestamp: Math.round(clock * 100 / 9), data: unit };
        decoder.decode(new EncodedVideoChunk(chunk));
        await sleep(gap, stop);
      }
    }
  } catch (error) {
    if (signal?.aborted || host.signal?.aborted) throw cancelled();
    if (typeof ended.signal.reason === 'string') fail(ended.signal.reason);
    if (ended.signal.aborted) throw cancelled();
    if (error instanceof CameraError) throw error;
    fail('cameraDecode'); // Requests report coded errors; what is left came from the decoder.
  } finally {
    stop.removeEventListener('abort', cleanup);
    cleanup();
    ended.abort();
  }
}
