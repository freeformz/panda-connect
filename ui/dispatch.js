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
// A lower-case method keeps the host transport from repeating a failed GET.
const thumbnailOperation = {
  id: 'pandaJobThumbnail', method: 'get', path: '/api/v1/modules/{namespace}/jobs/{device}/thumbnail', response: 'raw',
  anonymous: false,
};
const thumbnailHeader = { Accept: 'application/json', 'Cache-Control': 'no-cache, no-store' };
const maxThumbnail = 64 << 10;
const maxThumbnailSide = 120;
const hostJobID = /^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/;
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

const statusKeys = new Map([['IDLE', 'statusIdle'], ['BUSY', 'statusBusy'], ['PRINTING', 'statusPrinting'],
  ['PAUSED', 'statusPaused'], ['FINISHED', 'statusFinished'], ['STOPPED', 'statusStopped'], ['ERROR', 'statusError']]);

/** The message key of the header's status, or '' when the printer reports nothing known. Display only. */
export function printerStatus(device, { offline = false, attention = false } = {}) {
  if (offline) return 'statusOffline';
  if (attention) return 'statusAttention';
  return statusKeys.get(device?.state?.['/state']) ?? '';
}

/**
 * What the printer or host reports about a running job, or null when neither says one runs. Display only: nothing here
 * enables an action. Missing or implausible readings are left out, never guessed.
 */
export function activeJob(device, fallbackName = '') {
  const state = device?.state;
  const job = device?.job;
  if (!state || !(state['/state'] === 'PRINTING' || state['/state'] === 'PAUSED' || job?.running === true)) return null;
  const text = value => (typeof value === 'string' ? value : '');
  const number = value => (Number.isFinite(value) && value >= 0 ? value : null);
  const progress = number(state['/job/progress'] ?? job?.progress);
  return {
    name: text(state['/job/display']) || text(job?.display_name) || text(fallbackName),
    progress: progress === null || progress > 100 ? null : Math.round(progress),
    remaining: number(state['/job/time_remaining']),
  };
}

// Vibration compensation, bed surface scan, first layer inspection and build plate identification.
const keyStages = new Set([3, 9, 10, 11]);
// The /state each gcode_state of a job is reported as, per hostState in internal/telemetry/h3c.go. A verified clean stop
// reports its failed job as STOPPED.
const hostStates = new Map([['PREPARE', ['BUSY']], ['RUNNING', ['PRINTING']], ['PAUSE', ['PAUSED']],
  ['FINISH', ['FINISHED']], ['FAILED', ['ERROR', 'STOPPED']]]);
// Reviewed slice metadata. An exact match is only ever shown, never sent back.
const plateTypes = new Set(['cool_plate', 'eng_plate', 'hot_plate', 'textured_plate', 'supertack_plate',
  'textured_cool_plate', '3d_effect_plate']);

/** The plate a reviewed file was sliced for, or null when the review doesn't say so exactly. Display only. */
export function slicedPlate(review) {
  const value = review?.slice?.bed_type;
  return plateTypes.has(value) ? value : null;
}

const stageNumber = value => Number.isInteger(value) && value >= 0 && value <= 254;
// The last code named by get_stage_string in BambuStudio's DeviceManager.cpp (37b8262f), which names all from 0.
const lastNamedStage = 77;

/** A reported stage in the reader's language with its code, or only its number when it has no name. Display only. */
export function stageName(t, code) {
  if (code === null || code === 255) return t('stageUnknown');
  return code <= lastNamedStage ? `${t(`stage_${code}`)} (${code})` : t('stageOther', { number: code });
}

/**
 * The printer stages observed for the job this device report names, or null when the report carries no well-formed
 * ones for it. `active` is false once that job has finished or failed, and there is then no current stage. Display
 * only: observations can miss stages and say nothing about success, and nothing here enables an action.
 */
export function observedStages(device) {
  const state = device?.state;
  const stages = state?.['/bambu/stages'];
  const jobId = state?.['/job/id'];
  if (device?.connected !== true || typeof jobId !== 'string' || !jobId || stages?.job_id !== jobId
      || (device.job?.device_job_id ?? jobId) !== jobId) return null;
  const gcode = state['/bambu/gcode_state'];
  if (!hostStates.get(gcode)?.includes(state['/state'])) return null;
  const { current, recent, seen, truncated } = stages;
  if (typeof truncated !== 'boolean' || !Array.isArray(recent) || recent.length > 32 || !recent.every(stageNumber)
      || !Array.isArray(seen) || seen.length > keyStages.size || !seen.every(code => keyStages.has(code))
      || new Set(seen).size !== seen.length) return null;
  // 255 is the printer's word for no known stage. A known current stage is always the last transition.
  const known = current === 255 ? null : current;
  if (known !== null && (!stageNumber(known) || known !== recent.at(-1))) return null;
  const active = gcode !== 'FINISH' && gcode !== 'FAILED';
  return { jobId, gcode, active, current: active ? known : null, recent: [...recent], seen: [...seen], truncated };
}

/** True when a report shows the printer or a job is no longer at rest, so no print may be reviewed or started. */
export function occupied(device) {
  const state = device?.state?.['/state'];
  return state !== undefined && !states.has(state) || device?.job?.running === true;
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

/**
 * Re-read one device while visible: a single bounded GET at a time, until the returned stop function is called. onStale
 * reports a read that gave no usable evidence.
 */
export function watchDevice(host, printer, { visible, before, onDevice, onStale, interval = 4000 }) {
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
        } else if (!stopped.signal.aborted) {
          onStale?.();
        }
      } catch {
        // No new evidence: keep the last alert view. Review, start and controls still do their own fresh reads.
        if (!stopped.signal.aborted) onStale?.();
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
      || !Object.keys(value)
        .every(key => ['token', 'path', 'sha256', 'size', 'slice', 'sources', 'thumbnail_png'].includes(key))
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

/**
 * Decode a thumbnail: standard padded base64 of a PNG no larger than 64 KiB or 120 pixels a side. Anything else is
 * null; a thumbnail is only decoration and never affects review or start.
 */
export function thumbnailBlob(value) {
  if (typeof value !== 'string' || value.length > Math.ceil(maxThumbnail / 3) * 4 || value.length % 4
      || !/^[A-Za-z0-9+/]+={0,2}$/.test(value)) return null;
  const binary = atob(value);
  if (binary.length < 45 || binary.length > maxThumbnail) return null;
  const bytes = Uint8Array.from(binary, character => character.charCodeAt(0));
  const data = new DataView(bytes.buffer);
  const width = data.getUint32(16), height = data.getUint32(20);
  if (data.getUint32(0) !== 0x89504e47 || data.getUint32(4) !== 0x0d0a1a0a || data.getUint32(8) !== 13
      || data.getUint32(12) !== 0x49484452 || data.getUint32(bytes.length - 8) !== 0x49454e44
      || !width || !height || width > maxThumbnailSide || height > maxThumbnailSide) return null;
  return new Blob([bytes], { type: 'image/png' });
}

// The job a fresh device read names, if this operator may ask for its thumbnail.
function thumbnailJob(host, device, printer) {
  const state = device?.state;
  const jobId = device?.job?.id;
  const deviceJobId = state?.['/job/id'];
  if (!validIdentity(host, device, printer) || device.connected !== true || !Array.isArray(device.actions)
      || !device.actions.includes('operate') || state?.['/bambu/dispatch_enabled'] !== true
      || typeof jobId !== 'string' || !hostJobID.test(jobId) || typeof device.job.running !== 'boolean'
      || typeof deviceJobId !== 'string' || !deviceJobId) return null;
  return { jobId, deviceJobId, current: device.job.running, epoch: device.capability_epoch };
}

// The thumbnail of exactly that job, or null for a miss or any other answer.
async function readThumbnail(host, printer, job, signal) {
  const op = operation(host, signal);
  try {
    const response = await call(op.stop, () => host.client.transport.call(thumbnailOperation, {
      path: { namespace: host.namespace, device: printer.id }, header: thumbnailHeader,
    }, op.stop));
    const value = await jsonResponse(response, false, op.stop);
    if (!value || typeof value !== 'object' || Object.keys(value).length !== 4 || value.job_id !== job.jobId
        || value.device_job_id !== job.deviceJobId || value.current !== job.current) return null;
    const blob = thumbnailBlob(value.thumbnail_png);
    return blob && { blob, current: job.current };
  } catch {
    return null;
  } finally {
    op.done();
  }
}

/**
 * Follow the thumbnail of a device's current or last confirmed print. A job can appear before its start receipt has
 * populated the cache. Allow two more GETs on subsequent fresh device reads after a miss, never retrying a command.
 */
export function jobThumbnails(host, printer, onThumbnail) {
  let seenKey = '';
  let jobKey = '';
  let retries = 0;
  let request;
  let shown = false;
  function show(value) {
    if (!value && !shown) return;
    shown = !!value;
    onThumbnail(value);
  }
  function clear() {
    request?.abort();
    request = undefined;
    seenKey = '';
    jobKey = '';
    show(null);
  }
  function observe(device) {
    const job = thumbnailJob(host, device, printer);
    if (!job) return clear();
    const nextJob = JSON.stringify(job);
    const next = JSON.stringify([nextJob, device.state['/state'], device.state['/job/state'],
      device.state['/job/outcome']]);
    if (next !== seenKey) {
      retries = 2;
    } else if (request || shown || !retries) {
      return;
    } else {
      retries--;
    }
    request?.abort();
    // A state change of the same job keeps its picture while the answer is checked again.
    if (nextJob !== jobKey) show(null);
    seenKey = next;
    jobKey = nextJob;
    request = new AbortController();
    const { signal } = request;
    readThumbnail(host, printer, job, signal).then(value => {
      if (signal.aborted) return;
      request = undefined;
      show(value);
    });
  }
  return { observe, clear };
}

export { color as colorPattern, digest as digestPattern, source as sourcePattern, token as tokenPattern };
