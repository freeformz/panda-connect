// Reviewed plate pictures for the stock Jobs screens. One bounded GET answers every mounted cell and section of a
// registration. Display only: a picture is matched by the Connect job ID alone, and anything doubtful draws nothing.
import { thumbnailBlob } from './dispatch.js';

// A lower-case method keeps the host transport from repeating a failed GET.
const operation = {
  id: 'pandaJobPlates', method: 'get', path: '/api/v1/modules/{namespace}/jobs/plates', response: 'raw',
  anonymous: false,
};
const header = { Accept: 'application/json', 'Cache-Control': 'no-cache, no-store' };
const canonicalJobID = /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const maxPlates = 8;
// Eight 64 KiB pictures in base64, with room for the JSON around them.
const maxJSON = 768 << 10;

const exactKeys = (value, ...keys) => !!value && typeof value === 'object' && !Array.isArray(value)
  && Object.keys(value).length === keys.length && keys.every(key => Object.hasOwn(value, key));

// The whole answer, or nothing: one bad or repeated entry discards every picture in it.
function decode(value) {
  if (!exactKeys(value, 'plates') || !Array.isArray(value.plates) || value.plates.length > maxPlates) {
    throw new Error('malformed plates');
  }
  const plates = new Map();
  for (const row of value.plates) {
    if (!exactKeys(row, 'job_id', 'thumbnail_png') || typeof row.job_id !== 'string' || !canonicalJobID.test(row.job_id)
        || plates.has(row.job_id)) throw new Error('malformed plates');
    const blob = thumbnailBlob(row.thumbnail_png);
    if (!blob) throw new Error('malformed plates');
    plates.set(row.job_id, { png: row.thumbnail_png, blob, url: '' });
  }
  return plates;
}

// Settle with the work, or reject as soon as the signal aborts, whether or not the transport honors it.
async function abortable(signal, work) {
  signal.throwIfAborted();
  let onAbort;
  const cancelled = new Promise((_, reject) => {
    onAbort = () => reject(signal.reason);
    signal.addEventListener('abort', onAbort, { once: true });
  });
  try {
    return await Promise.race([work(), cancelled]);
  } finally {
    signal.removeEventListener('abort', onAbort);
  }
}

async function readPlates(host, signal) {
  const response = await abortable(signal, () => host.client.transport.call(operation, {
    path: { namespace: host.namespace }, header,
  }, signal));
  if (!(response instanceof Response) || response.status !== 200 || response.redirected
      || !/^application\/json(?:;|$)/i.test(response.headers.get('Content-Type') ?? '')
      || Number(response.headers.get('Content-Length')) > maxJSON || !response.body) {
    throw new Error('plates unavailable');
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder('utf-8', { fatal: true });
  let text = '';
  let size = 0;
  try {
    for (;;) {
      const { value, done } = await abortable(signal, () => reader.read());
      if (done) break;
      size += value.byteLength;
      if (size > maxJSON) throw new Error('plates too large');
      text += decoder.decode(value, { stream: true });
    }
    return decode(JSON.parse(text + decoder.decode()));
  } finally {
    reader.cancel().catch(() => {});
  }
}

/**
 * The pictures shared by one registration's Jobs surfaces. It reads only while one of them is mounted and the page is
 * visible, once per interval, one request at a time and never two starts closer than `gap`.
 */
export function createPlates(host, { interval = 20_000, gap = 2_000, deadline = 15_000,
  page = globalThis.document } = {}) {
  const watchers = new Set();
  // Job IDs asked for since the store was last idle, and those first asked for while a request was in flight.
  const asked = new Set();
  const late = new Set();
  let plates = new Map();
  let request;
  let timer;
  let due = 0;
  let started = -Infinity;
  let failed = false;
  let listening = false;

  function urlFor(jobId) {
    const plate = plates.get(jobId);
    if (!plate) return '';
    plate.url ||= URL.createObjectURL(plate.blob);
    return plate.url;
  }

  function publish(next) {
    const before = plates;
    // An unchanged picture keeps its URL, so that a revalidation does not make it flicker.
    for (const [jobId, plate] of next) {
      const old = before.get(jobId);
      if (old?.png === plate.png) plate.url = old.url;
    }
    plates = next;
    for (const watcher of watchers) watcher.show(urlFor(watcher.jobId));
    for (const [jobId, plate] of before) {
      if (plate.url && next.get(jobId)?.url !== plate.url) URL.revokeObjectURL(plate.url);
    }
  }

  function drop() {
    clearTimeout(timer);
    timer = undefined;
    request?.abort();
    request = undefined;
    late.clear();
    publish(new Map());
  }

  function schedule(delay) {
    if (host.signal.aborted || page.hidden || !watchers.size || request) return;
    const now = performance.now();
    const at = Math.max(now + delay, started + gap);
    if (timer !== undefined && due <= at) return;
    clearTimeout(timer);
    due = at;
    timer = setTimeout(load, at - now);
  }

  async function load() {
    timer = undefined;
    if (host.signal.aborted || page.hidden || !watchers.size) return;
    started = performance.now();
    const controller = request = new AbortController();
    const timeout = setTimeout(() => controller.abort(), deadline);
    let next = new Map();
    let ok = false;
    try {
      next = await readPlates(host, AbortSignal.any([controller.signal, host.signal]));
      ok = true;
    } catch {
      // No answer, including lost access: nothing earlier stays on screen.
    } finally {
      clearTimeout(timeout);
    }
    if (request !== controller) return;
    request = undefined;
    failed = !ok;
    // A job that appeared during the read may have been confirmed since: look once more soon.
    const soon = ok && [...late].some(jobId => !next.has(jobId));
    late.clear();
    publish(next);
    schedule(soon ? gap : interval);
  }

  function visibility() {
    if (page.hidden) drop();
    else schedule(0);
  }

  function stop() {
    drop();
    asked.clear();
    failed = false;
    if (listening) page.removeEventListener('visibilitychange', visibility);
    listening = false;
  }

  host.signal.addEventListener('abort', () => {
    stop();
    watchers.clear();
  }, { once: true });

  /** Calls `show` with the job's picture URL, or '' for none, until the returned function is called. */
  function watch(jobId, show) {
    if (host.signal.aborted || typeof jobId !== 'string' || !canonicalJobID.test(jobId)) {
      show('');
      return () => {};
    }
    const watcher = { jobId, show };
    watchers.add(watcher);
    if (!listening) page.addEventListener('visibilitychange', visibility);
    listening = true;
    show(page.hidden ? '' : urlFor(jobId));
    if (!asked.has(jobId)) {
      asked.add(jobId);
      // A newly listed job is looked up early, unless reads are currently failing.
      if (request) late.add(jobId);
      else if (!failed && !plates.has(jobId)) schedule(0);
    }
    if (timer === undefined) schedule(0);
    return () => {
      if (!watchers.delete(watcher) || watchers.size) return;
      // A cell that changes jobs leaves and returns in one update: only a store still unused afterwards stops.
      queueMicrotask(() => {
        if (!watchers.size) stop();
      });
    };
  }

  return { watch };
}
