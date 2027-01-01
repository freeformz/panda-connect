const header = { 'Cache-Control': 'no-cache, no-store' };
const VERBS = Object.freeze({
  pause: 'core.command.pause_print',
  resume: 'core.command.resume_print',
  stop: 'core.command.stop_print',
});
const tokenPattern = /^[0-9a-f]{32}$/;
const encoder = new TextEncoder();
const timeoutSeconds = 15;
const actions = ['pause', 'resume', 'stop'];
const refusalCodes = ['core.printer/COMMAND_REFUSED', 'core.printer/COMMAND_REFUSED_WITHOUT_REASON'];

class ControlsError extends Error {
  constructor(code) {
    super(code);
    this.code = code;
  }
}

function fail(code = 'controlsUnavailable') {
  throw new ControlsError(code);
}

function operation(host, signal) {
  const deadline = new AbortController();
  const stop = AbortSignal.any([signal, host?.signal, deadline.signal].filter(Boolean));
  const timer = setTimeout(() => deadline.abort(), timeoutSeconds * 1000);
  return {
    stop,
    timedOut: () => deadline.signal.aborted,
    done: () => { clearTimeout(timer); deadline.abort(); },
  };
}

async function call(stop, work) {
  stop.throwIfAborted();
  let abort;
  const cancelled = new Promise((_, reject) => {
    abort = () => reject(stop.reason);
    stop.addEventListener('abort', abort, { once: true });
  });
  try {
    return await Promise.race([work(), cancelled]);
  } finally {
    stop.removeEventListener('abort', abort);
  }
}

function validResultFlag(result, key) {
  return result[key] === undefined || typeof result[key] === 'boolean';
}

function validJobId(value) {
  return typeof value === 'string' && value.length > 0 && encoder.encode(value).length <= 128;
}

function validDevice(host, device, printer) {
  return device?.id === printer?.id && device.kind === 'printer' && device.vendor === 'Bambu Lab'
    && device.model === 'X1 Carbon' && typeof device.driver === 'string' && device.driver
    && host.self === `driver:${device.driver}` && device.retired !== true && device.connected === true
    && Number.isSafeInteger(device.capability_epoch) && Array.isArray(device.actions)
    && device.actions.includes('operate');
}

function verbAllowed(device, verb) {
  return Array.isArray(device.verbs) && device.verbs.includes(VERBS[verb]);
}

function stateText(state, path) {
  return typeof state?.[path] === 'string' ? state[path] : undefined;
}

const AMS_MAPPING_ERROR = 0x07ff8012;
const JOB_CANCELED_ERROR = 0x0300400c;

/** Return the operator-facing alert key that makes every print action unsafe. */
export function controlAlert(state) {
  // A full report can clear previously active alerts by omitting these fields (projected as null).
  const printError = state?.['/bambu/print_error'] ?? 0;
  const hms = state?.['/bambu/hms'] ?? [];
  if (printError === AMS_MAPPING_ERROR && state['/state'] === 'PAUSED' && state['/bambu/gcode_state'] === 'PAUSE') {
    return 'controlsAmsMappingFailed';
  }
  if (!Array.isArray(hms) || hms.length) return 'controlsAlert';
  if (printError === JOB_CANCELED_ERROR && state['/state'] === 'ERROR' && state['/bambu/gcode_state'] === 'FAILED') {
    return 'controlsJobCanceled';
  }
  return printError === 0 ? null : 'controlsAlert';
}

const strongJobId = /^(?:task|subtask|start):(.*)$/s;
const stoppedStates = new Set(['ERROR', 'STOPPED']);

function strongStoppedJobId(value) {
  if (!validJobId(value)) return false;
  const vendorId = strongJobId.exec(value)?.[1];
  return !!vendorId && vendorId.trim() === vendorId && vendorId !== '0' && vendorId !== 'null';
}

function nonEmptyText(value) {
  return typeof value === 'string' && value.length > 0;
}

/**
 * True only for a positively verified clean stop: the device still names its failed job, but reports no alert, dialog,
 * control token or heat target, the host has no current job, and its previous job is that ended, failed print. Missing
 * or null evidence is never accepted. This does not mean that the printer is idle or that its build plate is clear.
 */
export function cleanStopped(device, jobs) {
  const state = device?.state;
  const jobId = state?.['/job/id'];
  if (state?.['/state'] !== 'STOPPED' || state['/job/state'] !== 'ERROR' || state['/job/outcome'] !== 'failed'
      || !strongStoppedJobId(jobId) || (state['/job/running'] ?? false) !== false || device.dialog != null
      || state['/bambu/control_token'] != null
      || state['/bambu/gcode_state'] !== 'FAILED' || state['/bambu/print_error'] !== 0
      || !Array.isArray(state['/bambu/hms']) || state['/bambu/hms'].length !== 0
      || state['/temperature/bed_target'] !== 0 || state['/tools/0/nozzle_target_temp'] !== 0
      || !jobs || typeof jobs !== 'object' || Array.isArray(jobs) || jobs.current != null) return false;
  const last = jobs.last;
  if (!last || !nonEmptyText(last.id) || !nonEmptyText(device.id) || last.device_id !== device.id
      || last.device_job_id !== jobId || !stoppedStates.has(last.state) || last.outcome !== 'failed'
      || !nonEmptyText(last.ended)) return false;
  const summary = device.job;
  return summary == null || summary.running === false && summary.id === last.id
    && summary.device_job_id === jobId && summary.state === last.state;
}

function jobMatches(current, device, jobId, state) {
  if (!current || current.device_id !== device.id || typeof current.id !== 'string' || !current.id
      || current.device_job_id !== jobId || current.state !== state['/state']
      || current.ended !== undefined || current.outcome !== undefined) return false;
  const summary = device.job;
  return summary && summary.running === true && summary.device_job_id === jobId
    && typeof summary.id === 'string' && summary.id === current.id && summary.state === state['/state'];
}

/**
 * True when a newer report of the device no longer matches what these controls were read from: another device, job,
 * state or control token. A field the report doesn't carry at all is no evidence of a change, except state and job.
 */
export function controlsOutdated(snapshot, device) {
  if (!snapshot || !device) return false;
  const before = snapshot.state;
  const state = device.state ?? {};
  const changed = (was, is) => is !== undefined && (was ?? null) !== is;
  return device.id !== snapshot.device.id || device.connected === false || device.retired === true
    || before['/state'] !== state['/state'] || (before['/job/id'] ?? null) !== (state['/job/id'] ?? null)
    || changed(before['/bambu/gcode_state'], state['/bambu/gcode_state'])
    || changed(before['/bambu/control_token'], state['/bambu/control_token'])
    || changed(snapshot.device.capability_epoch, device.capability_epoch)
    || changed(snapshot.device.job?.id, device.job?.id);
}

export async function readControls(host, printer, signal) {
  const op = operation(host, signal);
  try {
    if (!printer?.id || op.stop.aborted) throw new DOMException('Cancelled', 'AbortError');
    const device = await call(op.stop,
      () => host.client.getDevice({ path: { device_id: printer.id }, header }, op.stop));
    op.stop.throwIfAborted();
    if (!validDevice(host, device, printer)) fail('controlsUnavailable');
    const state = device.state;
    if (!state || typeof state !== 'object' || Array.isArray(state)) fail('controlsUnavailable');
    const machineState = stateText(state, '/state');
    const gcodeState = stateText(state, '/bambu/gcode_state');
    const alert = controlAlert(state);
    if (alert) return { device, state, current: null, phase: 'alert', alert };
    if (state['/bambu/controls_enabled'] !== true) {
      return { device, state, current: null, phase: 'disabled' };
    }
    if (machineState === 'STOPPED') {
      const jobs = await call(op.stop,
        () => host.client.getDeviceJobs({ path: { device_id: printer.id }, header }, op.stop));
      op.stop.throwIfAborted();
      return { device, state, current: null, phase: cleanStopped(device, jobs) ? 'stopped' : 'unsafe' };
    }
    if (!['PRINTING', 'PAUSED'].includes(machineState) || !['RUNNING', 'PAUSE'].includes(gcodeState)) {
      return { device, state, current: null, phase: ['IDLE', 'FINISHED'].includes(machineState) ? 'idle' : 'unsafe' };
    }
    const token = stateText(state, '/bambu/control_token');
    const jobId = stateText(state, '/job/id');
    if (!tokenPattern.test(token ?? '') || !validJobId(jobId)) {
      return { device, state, current: null, phase: 'notReady' };
    }
    const jobs = await call(op.stop,
      () => host.client.getDeviceJobs({ path: { device_id: printer.id }, header }, op.stop));
    op.stop.throwIfAborted();
    if (!jobMatches(jobs?.current, device, jobId, state)) {
      return { device, state, current: null, phase: 'notReady' };
    }
    const current = jobs.current;
    const available = {};
    if (machineState === 'PRINTING' && gcodeState === 'RUNNING') {
      available.pause = verbAllowed(device, 'pause');
      available.stop = verbAllowed(device, 'stop');
    }
    if (machineState === 'PAUSED' && gcodeState === 'PAUSE') {
      available.resume = verbAllowed(device, 'resume');
      available.stop = verbAllowed(device, 'stop');
    }
    if (!Object.values(available).some(Boolean)) return { device, state, token, jobId, current, phase: 'noRights' };
    return { device, state, token, jobId, current, phase: 'ready', available };
  } catch (error) {
    if (op.timedOut()) fail('controlsTimeout');
    throw error;
  } finally {
    op.done();
  }
}

function commandKey() {
  if (!globalThis.crypto?.getRandomValues) return undefined;
  return Array.from(globalThis.crypto.getRandomValues(new Uint8Array(16)), byte =>
    byte.toString(16).padStart(2, '0')).join('');
}

export async function sendControl(host, snapshot, action, signal) {
  if (!actions.includes(action) || !snapshot || snapshot.phase !== 'ready'
      || snapshot.alert || controlAlert(snapshot.state) || !snapshot.available?.[action] || !VERBS[action]) {
    fail('controlsUnavailable');
  }
  const key = commandKey();
  if (!key) fail('controlsUnavailable');
  const args = { job_id: snapshot.jobId, token: snapshot.token };
  if (action === 'stop') args.confirm = 'stop';
  const op = operation(host, signal);
  try {
    op.stop.throwIfAborted();
    const result = await call(op.stop, () => host.client.sendDeviceCommand({
      path: { device_id: snapshot.device.id },
      header,
      body: { verb: VERBS[action], args, key },
    }, op.stop));
    op.stop.throwIfAborted();
    if (result?.ok === false && refusalCodes.includes(result.fault_code)) fail('controlsRefused');
    if (result?.ok !== true || typeof result.command_id !== 'string' || !result.command_id
        || !validResultFlag(result, 'pending') || !validResultFlag(result, 'duplicate')
        || !validResultFlag(result, 'running') || result.pending === true || result.duplicate === true
        || result.running === true || result.fault_code !== undefined || result.ignored !== undefined
        || result.substituted !== undefined || result.warning !== undefined || result.warnings !== undefined) {
      fail('controlsUncertain');
    }
    return result;
  } catch (error) {
    if (op.timedOut()) fail('controlsUncertain');
    if (refusalCodes.includes(error?.code)) fail('controlsRefused');
    throw error;
  } finally {
    op.done();
  }
}

export { ControlsError, VERBS };
