// Stock beta.4 on X1C 01.12.01.00 after an operator cancel and a cleared alert: the printer still reports FAILED and
// names its job, while the host has no current job. Synthetic identifiers only.
const printerId = '12222222-3333-4444-8555-666666666666';
const rowId = '0199e3a4-5bb5-7aac-8a2c-9c3982e6373f';

export function stoppedDevice(jobId = 'task:2286') {
  return {
    id: printerId, name: 'Bench', kind: 'printer', vendor: 'Bambu Lab', model: 'X1 Carbon', driver: 'studio-driver',
    retired: false, connected: true, firmware: '01.12.01.00', capability_epoch: 1, actions: ['observe', 'operate'],
    verbs: ['core.command.pause_print', 'core.command.resume_print', 'core.command.stop_print'],
    state: {
      '/state': 'STOPPED', '/job/state': 'ERROR', '/job/outcome': 'failed', '/job/id': jobId,
      '/bambu/gcode_state': 'FAILED', '/bambu/print_error': 0, '/bambu/hms': [],
      '/temperature/bed_target': 0, '/tools/0/nozzle_target_temp': 0,
      '/bambu/dispatch_enabled': true, '/bambu/controls_enabled': true,
    },
    job: { id: rowId, device_job_id: jobId, state: 'ERROR', running: false },
  };
}

// The HTTP jobs route omits `current` when no print is on the bed.
export function stoppedJobs(jobId = 'task:2286') {
  return {
    last: {
      id: rowId, device_id: printerId, device_job_id: jobId, state: 'ERROR', outcome: 'failed',
      ended: '2025-01-01T00:00:00Z',
    },
  };
}

const set = (path, value) => device => { device.state[path] = value; };
const drop = path => device => { delete device.state[path]; };

export const stoppedMutations = [
  ...Object.entries({
    '/state': ['ERROR', 'IDLE', 'FINISHED', 'BUSY', null],
    '/job/state': ['STOPPED', 'FINISHED', null],
    '/job/outcome': ['finished', 'cancelled', null],
    '/job/id': ['task:0', 'task:9999', null],
    '/job/running': [true, 'false'],
    '/bambu/gcode_state': ['IDLE', 'FINISH', 'RUNNING', 'PAUSE', null],
    '/bambu/print_error': [1, 0x0300400c, '0', null],
    '/bambu/hms': [[{ code: 1 }], {}, '[]', null],
    '/temperature/bed_target': [60, '0', null],
    '/tools/0/nozzle_target_temp': [220, '0', null],
  }).flatMap(([path, values]) => values.map(value => [`${path} = ${JSON.stringify(value)}`, set(path, value)])),
  ...['/job/state', '/job/outcome', '/job/id', '/bambu/gcode_state', '/bambu/print_error', '/bambu/hms',
    '/temperature/bed_target', '/tools/0/nozzle_target_temp'].map(path => [`missing ${path}`, drop(path)]),
  ['a current job', (_, jobs) => {
    jobs.current = { device_id: printerId, device_job_id: 'task:2286', state: 'ERROR' };
  }],
  ['a dialog', device => { device.dialog = { id: 'dialog' }; }],
  ['a control token', set('/bambu/control_token', '0123456789abcdef0123456789abcdef')],
  ['a running summary', device => { device.job.running = true; }],
  ['a summary without running', device => { delete device.job.running; }],
  ['another summary row', device => { device.job.id = 'other'; }],
  ['a summary without a row id', device => { delete device.job.id; }],
  ['another summary job', device => { device.job.device_job_id = 'task:9999'; }],
  ['a printing summary', device => { device.job.state = 'PRINTING'; }],
  ['a summary state unlike the last job', device => { device.job.state = 'STOPPED'; }],
  ['no last job', (_, jobs) => { delete jobs.last; }],
  ['no previous record at all', (device, jobs) => { delete device.job; delete jobs.last; }],
  ...Object.entries({
    id: ['', 7, undefined],
    device_id: ['other', undefined],
    device_job_id: ['task:9999', 'subtask:2286', undefined],
    state: ['PRINTING', 'FINISHED', undefined],
    outcome: ['finished', 'cancelled', 'unknown', '', undefined],
    ended: ['', null, undefined],
  }).flatMap(([field, values]) => values.map(value =>
    [`last ${field} = ${JSON.stringify(value)}`, (_, jobs) => { jobs.last[field] = value; }])),
];
