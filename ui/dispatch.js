// Opt-in X1 Carbon print dispatch through Panda's private, same-origin endpoint. This module never uses a core
// command and never retries a POST: after a successful POST, an absent or contradictory job receipt is uncertain.
import { cleanStopped, controlAlert } from './controls.js';
const header = { 'Content-Type': 'application/json', Accept: 'application/json' };
const reviewOperation = {
  id: 'pandaDispatchReview', method: 'post', path: '/api/v1/modules/{namespace}/dispatch/{device}/review', response: 'raw',
  body: 'application/json', anonymous: false,
};
const startOperation = {
  id: 'pandaDispatchStart', method: 'post', path: '/api/v1/modules/{namespace}/dispatch/{device}/start', response: 'raw',
  body: 'application/json', anonymous: false,
};
const uuid = /^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$/;
const token = /^[a-f0-9]{32}$/;
const digest = /^[a-f0-9]{64}$/;
const color = /^#[0-9a-fA-F]{6}$/;
const source = /^(?:[A-B][1-4]|external)$/;
const basename = /^(?!\.)[^/\\%:;?*"<>|\[\]{}\p{Cc}\p{Cs}]+\.gcode\.3mf$/iu;
const reviewPath = /^\/sdcard\/(?!\.)[^/\\%:;?*"<>|\[\]{}\p{Cc}\p{Cs}]+\.gcode\.3mf$/iu;
const maxJSON = 128 << 10;
const deadlineMS = 15_000;
const postDeadlineMS = 95_000;
const states = new Set(['IDLE', 'FINISHED', 'STOPPED']);
// Raw HMS attr/code of the toolhead camera lens maintenance notice, 0C00-0100-0001-0004.
const lensAttr = 201326848;
const lensCode = 65540;
const hmsAdvice = new Map([
  ['0300-0900-0002-0003', 'hmsExtrusion'],
  ['0701-7000-0002-0002', 'hmsAmsB1'],
  ['0C00-0100-0001-0004', 'hmsLens'],
  ['0C00-0100-0002-0008', 'hmsCameraImage'],
  ['0C00-0300-0003-0008', 'hmsSpaghetti'],
  ['0C00-0300-0003-001B', 'hmsSpaghetti'],
  ['12FF-8000-0002-0001', 'hmsSpool'],
]);
const usedSources = new Set(['A1', 'A2', 'A3', 'A4', 'B1', 'B2', 'B3', 'B4', 'external']);

export class DispatchError extends Error {
  constructor(code) {
    super(code);
    this.code = code;
  }
}

function fail(code = 'dispatchUnavailable') {
  throw new DispatchError(code);
}

function abort(error, signal) {
  return signal?.aborted || error?.name === 'AbortError' || error?.code === 'ABORT_ERR';
}

function status(error) {
  const problem = error?.problem ?? error?.body;
  return error?.status ?? problem?.status;
}

function classify(error, afterStart = false) {
  const http = status(error);
  if (http === 403 || error?.code === 'core.auth/ACCESS_DENIED') return 'dispatchForbidden';
  if (http === 400) return 'dispatchMalformed';
  if (http === 409) return 'dispatchUnsafe';
  if (http === 503) return afterStart ? 'dispatchUncertain' : 'dispatchUnavailable';
  return afterStart ? 'dispatchUncertain' : 'dispatchUnavailable';
}

function operation(host, signal, milliseconds = deadlineMS) {
  const deadline = new AbortController();
  const stop = AbortSignal.any([signal, host?.signal, deadline.signal].filter(Boolean));
  const timer = setTimeout(() => deadline.abort(), milliseconds);
  return { stop, timedOut: () => deadline.signal.aborted, done: () => { clearTimeout(timer); deadline.abort(); } };
}

async function call(stop, work) {
  stop.throwIfAborted();
  let onAbort;
  const cancelled = new Promise((_, reject) => {
    onAbort = () => reject(stop.reason);
    stop.addEventListener('abort', onAbort, { once: true });
  });
  try {
    return await Promise.race([work(), cancelled]);
  } finally {
    stop.removeEventListener('abort', onAbort);
  }
}

/** True only when an X1C on the verified firmware reports the lens notice and nothing else. */
function lensOnly(device) {
  const state = device?.state;
  const hms = state?.['/bambu/hms'];
  if (device?.vendor !== 'Bambu Lab' || device.model !== 'X1 Carbon' || device.firmware !== '01.12.01.00'
      || state?.['/bambu/print_error'] !== 0 || !Array.isArray(hms) || hms.length !== 1) return false;
  const [issue] = hms;
  return !!issue && typeof issue === 'object' && !Array.isArray(issue) && Object.keys(issue).length === 2
    && Object.hasOwn(issue, 'attr') && Object.hasOwn(issue, 'code')
    && issue.attr === lensAttr && issue.code === lensCode;
}

function atRest(state) {
  return state?.['/state'] === 'IDLE' && state['/bambu/gcode_state'] === 'IDLE'
    || state?.['/state'] === 'FINISHED' && state['/bambu/gcode_state'] === 'FINISH';
}

/**
 * The alert that blocks print review and start. Only an idle or finished X1C may tolerate the lone lens notice;
 * controlAlert() stays strict for the controls of an active job.
 */
export function dispatchAlert(device) {
  return lensOnly(device) && atRest(device.state) ? null : controlAlert(device?.state);
}

/**
 * Keep a confirmed receipt visible while its job prepares or runs with the lens notice; this enables no action. The
 * stock fleet can advance /state without gcode_state, so on a fleet row alone gcode_state may still read as at rest.
 */
export function revokesReceipt(device, fleetRow = false) {
  if (!dispatchAlert(device)) return false;
  if (!lensOnly(device)) return true;
  const state = device.state;
  const running = { BUSY: 'PREPARE', PRINTING: 'RUNNING' }[state['/state']];
  const gcode = state['/bambu/gcode_state'];
  return !running || !(gcode === running || fleetRow && (gcode === 'IDLE' || gcode === 'FINISH'));
}

const uint32 = value => Number.isInteger(value) && value >= 0 && value <= 0xffffffff;
const hexGroups = value => value.toString(16).toUpperCase().padStart(8, '0').replace(/^(.{4})/, '$1-');

/** What to show of a device's HMS list: formatted numeric codes only, never other text from the printer. */
export function hmsReport(device) {
  const hms = device?.state?.['/bambu/hms'] ?? [];
  const codes = new Set();
  let unreadable = false;
  for (const issue of Array.isArray(hms) ? hms : [hms]) {
    if (uint32(issue?.attr) && uint32(issue?.code)) codes.add(`${hexGroups(issue.attr)}-${hexGroups(issue.code)}`);
    else unreadable = true;
  }
  const lens = lensOnly(device);
  return {
    issues: Array.from(codes, code => ({ code, advice: hmsAdvice.get(code) ?? 'hmsUnknown' })),
    unreadable,
    lensOnly: lens,
    restricted: lens && !atRest(device.state),
  };
}

/** The alert-relevant part of a device, to tell whether the host's fleet has changed since a fresh read. */
export function alertKey(device) {
  const state = device?.state;
  return JSON.stringify(state ? [state['/state'], state['/bambu/gcode_state'], state['/bambu/print_error'],
    state['/bambu/hms']] : null);
}

/**
 * The devices that decide what is blocked. A fresh read supersedes a fleet row that has not changed since that read
 * began, since the stock fleet does not deliver HMS-only changes. A changed fleet row applies at once, beside it.
 */
export function currentDevices(fresh, fleet) {
  if (!fresh) return fleet ? [fleet] : [];
  return fleet && alertKey(fleet) !== fresh.fleetKey ? [fresh.device, fleet] : [fresh.device];
}

/** Re-read one device while visible: a single bounded GET at a time, until the returned stop function is called. */
export function watchDevice(host, printer, { visible, before, onDevice, interval = 4000 }) {
  const stopped = new AbortController();
  let timer;
  async function tick() {
    if (!host.signal.aborted && visible()) {
      const op = operation(host, stopped.signal, interval);
      try {
        const mark = before();
        const device = await call(op.stop, () => host.client.getDevice(
          { path: { device_id: printer.id }, header: { 'Cache-Control': 'no-cache, no-store' } }, op.stop));
        if (!op.stop.aborted && validIdentity(host, device, printer) && device.connected === true && device.state) {
          onDevice(device, mark);
        }
      } catch {
        // No new evidence: keep the last view. Review, start and controls still do their own fresh reads.
      } finally {
        op.done();
      }
    }
    if (!stopped.signal.aborted && !host.signal.aborted) timer = setTimeout(tick, interval);
  }
  tick();
  return () => {
    stopped.abort();
    clearTimeout(timer);
  };
}

function validIdentity(host, device, printer) {
  return device?.id === printer?.id && uuid.test(device.id) && device.kind === 'printer'
    && device.vendor === 'Bambu Lab' && device.model === 'X1 Carbon' && typeof device.driver === 'string'
    && device.driver && host.self === `driver:${device.driver}` && device.retired !== true;
}

function cleanJob(device, jobs, state) {
  const current = jobs?.current;
  const jobID = state?.['/job/id'];
  if (device?.job?.running === true || current && current.device_id !== device.id) return false;
  if (state?.['/state'] === 'STOPPED') return cleanStopped(device, jobs);
  if (current === undefined || current === null) {
    if (state?.['/state'] === 'IDLE') return jobID === undefined || jobID === null || jobID === '' || jobID === '0';
    return state?.['/state'] === 'FINISHED' && state?.['/job/state'] === 'FINISHED'
      && state?.['/job/outcome'] === 'finished' && (device.job == null || device.job.running === false);
  }
  // FINISHED projections may retain the prior ID. Accept only the explicit terminal projection, never an unknown
  // or active row; this is the stock beta.4 no-current-job shape.
  return false;
}

function validIssues(device) {
  if (device.issues === undefined) return true;
  if (!Array.isArray(device.issues)) return false;
  return device.issues.every(issue => issue && issue.reason === 'no_capability_profile' && issue.severity === 'info');
}

function eligible(host, device, jobs, printer) {
  const state = device?.state;
  return validIdentity(host, device, printer) && validIssues(device) && device.connected === true
    && device.firmware === '01.12.01.00' && Array.isArray(device.actions) && device.actions.includes('operate')
    && state && typeof state === 'object' && !dispatchAlert(device)
    && state['/bambu/dispatch_enabled'] === true && states.has(state['/state'])
    && cleanJob(device, jobs, state);
}

/** Read the current Connect device and job projection. No print request is made here. */
export async function readDispatchSnapshot(host, printer, signal) {
  const op = operation(host, signal);
  try {
    if (!printer?.id || !uuid.test(printer.id)) fail('dispatchUnavailable');
    const device = await call(op.stop, () => host.client.getDevice({ path: { device_id: printer.id }, header }, op.stop));
    op.stop.throwIfAborted();
    if (!validIdentity(host, device, printer)) fail('dispatchUnavailable');
    const state = device.state;
    if (!state || typeof state !== 'object' || Array.isArray(state)) fail('dispatchUnavailable');
    const jobs = await call(op.stop, () => host.client.getDeviceJobs({ path: { device_id: printer.id }, header }, op.stop));
    op.stop.throwIfAborted();
    if (jobs !== null && (typeof jobs !== 'object' || Array.isArray(jobs))) fail('dispatchUnavailable');
    return { device, state, jobs, current: jobs?.current ?? null, eligible: eligible(host, device, jobs, printer) };
  } catch (error) {
    if (error instanceof DispatchError) throw error;
    if (abort(error, op.stop)) {
      if (op.timedOut()) fail('dispatchUnavailable');
      throw new DOMException('Cancelled', 'AbortError');
    }
    fail(classify(error));
  } finally {
    op.done();
  }
}

function validSource(row) {
  return row && typeof row === 'object' && typeof row.label === 'string' && source.test(row.label)
    && typeof row.material === 'string' && row.material.length > 0 && row.material.length <= 128
    && typeof row.color === 'string' && color.test(row.color);
}

function validReview(value, expectedPath, expectedSize) {
  if (!value || typeof value !== 'object' || Array.isArray(value)
      || !Object.keys(value).every(key => ['token', 'path', 'sha256', 'size', 'slice', 'sources'].includes(key))
      || !token.test(value.token)
      || typeof value.path !== 'string' || value.path !== expectedPath || !digest.test(value.sha256)
      || !Number.isSafeInteger(value.size) || value.size < 0 || value.size !== expectedSize) return false;
  const slice = value.slice;
  if (!slice || typeof slice !== 'object' || !Number.isSafeInteger(slice.plate) || slice.plate < 1
      || typeof slice.model !== 'string' || !slice.model || typeof slice.nozzle !== 'string' || !slice.nozzle
      || !Array.isArray(slice.filaments) || !slice.filaments.length || !Array.isArray(value.sources)) return false;
  const IDs = new Set();
  for (const filament of slice.filaments) {
    if (!filament || typeof filament !== 'object' || !Number.isSafeInteger(filament.id) || filament.id < 1
        || IDs.has(filament.id) || typeof filament.material !== 'string' || !filament.material
        || typeof filament.color !== 'string' || !color.test(filament.color)) return false;
    IDs.add(filament.id);
  }
  const labels = new Set();
  for (const row of value.sources) {
    if (!validSource(row) || labels.has(row.label)) return false;
    labels.add(row.label);
  }
  return true;
}

async function jsonResponse(response, afterStart, stop) {
  if (!(response instanceof Response)) fail(afterStart ? 'dispatchUncertain' : 'dispatchUnavailable');
  if (response.status !== 200) {
    if (response.status === 403) fail('dispatchForbidden');
    if (response.status === 400) fail('dispatchMalformed');
    if (response.status === 409) fail('dispatchUnsafe');
    if (response.status === 503) fail(afterStart ? 'dispatchUncertain' : 'dispatchUnavailable');
    fail(afterStart ? 'dispatchUncertain' : 'dispatchUnavailable');
  }
  if (stop.aborted || response.redirected || !/^application\/json(?:;|$)/i.test(response.headers.get('Content-Type') ?? '')
      || Number(response.headers.get('Content-Length')) > maxJSON) fail(afterStart ? 'dispatchUncertain' : 'dispatchMalformed');
  let text = '';
  const decoder = new TextDecoder('utf-8', { fatal: true });
  const reader = response.body?.getReader();
  if (!reader) fail(afterStart ? 'dispatchUncertain' : 'dispatchUnavailable');
  try {
    for (;;) {
      const { value, done } = await call(stop, () => reader.read());
      if (done) break;
      text += decoder.decode(value, { stream: true });
      if (text.length > maxJSON) fail(afterStart ? 'dispatchUncertain' : 'dispatchUnavailable');
    }
    text += decoder.decode();
    return JSON.parse(text);
  } catch (error) {
    if (error instanceof DispatchError) throw error;
    fail(afterStart ? 'dispatchUncertain' : 'dispatchMalformed');
  } finally {
    reader.cancel().catch(() => {});
  }
}

async function post(host, printer, operationDefinition, body, signal, afterStart) {
  const op = operation(host, signal, postDeadlineMS);
  try {
    const response = await call(op.stop, () => host.client.transport.call(operationDefinition, {
      path: { namespace: host.namespace, device: printer.id }, header, body,
    }, op.stop));
    return await jsonResponse(response, afterStart, op.stop);
  } catch (error) {
    if (error instanceof DispatchError) throw error;
    if (abort(error, op.stop)) {
      if (op.timedOut()) fail(afterStart ? 'dispatchUncertain' : 'dispatchUnavailable');
      throw new DOMException('Cancelled', 'AbortError');
    }
    fail(classify(error, afterStart));
  } finally {
    op.done();
  }
}

function canonicalPath(file) {
  if (typeof file?.path !== 'string') return undefined;
  if (file.path.startsWith('sdcard/')) return `/sdcard/${file.path.slice('sdcard/'.length)}`;
  if (file.path.startsWith('/sdcard/')) return file.path;
  return undefined;
}

function validFile(printer, file) {
  const path = canonicalPath(file);
  return file?.printerId === printer?.id && path !== undefined && basename.test(path.slice('/sdcard/'.length))
    && path === `/sdcard/${path.slice('/sdcard/'.length)}` && Number.isSafeInteger(file.size) && file.size >= 0;
}

/** Request a review only after the caller has displayed an eligible fresh snapshot. */
export async function reviewDispatch(host, printer, file, snapshot, signal) {
  if (!validFile(printer, file) || !snapshot?.eligible || snapshot.device?.id !== printer.id) fail('dispatchUnsafe');
  const path = canonicalPath(file);
  return post(host, printer, reviewOperation, { path }, signal, false).then(value => {
    if (!validReview(value, path, file.size)) fail('dispatchMalformed');
    return value;
  });
}

function validSelections(review, selections) {
  if (!Array.isArray(selections) || selections.length !== review.slice.filaments.length) return false;
  const IDs = new Set(review.slice.filaments.map(filament => filament.id));
  const seen = new Set();
  for (const row of selections) {
    if (!row || typeof row !== 'object' || !Number.isSafeInteger(row.id) || !IDs.has(row.id) || seen.has(row.id)
        || typeof row.source !== 'string' || !usedSources.has(row.source)) return false;
    seen.add(row.id);
  }
  const pickedSources = new Set(selections.map(row => row.source));
  const external = selections.some(row => row.source === 'external');
  return seen.size === IDs.size && pickedSources.size === selections.length && (!external || selections.length === 1)
    && selections.every(row => {
      const filament = review.slice.filaments.find(item => item.id === row.id);
      return review.sources.some(item => item.label === row.source && item.material === filament.material);
    });
}

// Copy the only three operator choices into a new object. Anything missing, extra or non-boolean is refused.
function printOptions(options) {
  if (!options || typeof options !== 'object' || Array.isArray(options) || Object.keys(options).length !== 3
      || !['timelapse', 'bed_leveling', 'flow_calibration'].every(key => Object.hasOwn(options, key))) return undefined;
  const { timelapse, bed_leveling, flow_calibration } = options;
  if ([timelapse, bed_leveling, flow_calibration].some(value => typeof value !== 'boolean')) return undefined;
  return { timelapse, bed_leveling, flow_calibration };
}

function validResult(value) {
  return value && typeof value === 'object' && !Array.isArray(value) && Object.keys(value).every(key => key === 'job_id')
    && typeof value.job_id === 'string'
    && value.job_id.length > 0 && value.job_id.length <= 128 && !/[\u0000-\u001f\u007f]/.test(value.job_id);
}

function samePrinterSnapshot(before, after) {
  // A printer can reuse a job ID. The host row must still be the one we reviewed.
  if (before?.state?.['/state'] === 'STOPPED' && before.jobs?.last?.id !== after?.jobs?.last?.id) return false;
  const beforeActions = before?.device?.actions;
  const afterActions = after?.device?.actions;
  return after?.eligible && before?.device?.id === after?.device?.id
    && before.device?.capability_epoch === after.device?.capability_epoch
    && before.device?.firmware === after.device?.firmware && JSON.stringify(beforeActions) === JSON.stringify(afterActions)
    && before.state?.['/bambu/dispatch_enabled'] === after.state?.['/bambu/dispatch_enabled']
    && before.state?.['/state'] === after.state?.['/state'] && before.state?.['/job/id'] === after.state?.['/job/id']
    && before.state?.['/job/state'] === after.state?.['/job/state'] && before.state?.['/job/outcome'] === after.state?.['/job/outcome'];
}

/** Publish once, then verify a newly reported current device_job_id. Never retries the POST. */
export async function startDispatch(host, printer, review, selections, options, before, signal) {
  const chosen = printOptions(options);
  if (!validReview(review, review?.path, review?.size) || !reviewPath.test(review.path)
      || !validSelections(review, selections) || !chosen || !before?.eligible) fail('dispatchUnsafe');
  const fresh = await readDispatchSnapshot(host, printer, signal);
  if (!samePrinterSnapshot(before, fresh)) fail('dispatchUnsafe');
  const body = { token: review.token, sha256: review.sha256, plate: review.slice.plate, selections,
    options: chosen, confirm: 'start' };
  let result;
  try {
    result = await post(host, printer, startOperation, body, signal, true);
    if (!validResult(result)) fail('dispatchUncertain');
    const jobs = await host.client.getDeviceJobs({ path: { device_id: printer.id }, header }, signal);
    const current = jobs?.current;
    if (!current || current.device_id !== printer.id || current.device_job_id !== result.job_id
        || current.ended !== undefined || current.outcome !== undefined) fail('dispatchUncertain');
    return { ...result, current };
  } catch (error) {
    if (error instanceof DispatchError) throw error;
    if (abort(error, signal)) throw new DOMException('Cancelled', 'AbortError');
    fail('dispatchUncertain');
  }
}

export { color as colorPattern, digest as digestPattern, source as sourcePattern, token as tokenPattern };
