// Synthetic Connect module host for test-layout.mjs, run in the test's browser page. Every host call is answered from
// memory: there is no printer, API or upload behind it. All names and identifiers here are made up.
import { mount } from 'svelte';
import register from '/ui/index.js';

const params = new URLSearchParams(location.search);
const strings = await (await fetch(`/ui/locales/${params.get('lang') ?? 'en'}.json`)).json();
const hms = { lens: [{ attr: 201326848, code: 65540 }], fault: [{ attr: 0x12ff8000, code: 0x00020001 }] };
const id = '11111111-2222-4333-8444-555555555555';
const jobId = '66666666-7777-4888-8999-000000000000';
const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=';
// Newest first. The long unbroken name stresses narrow layouts.
const files = ['Synthetic cube', `Synthetic_${'very_long_name_'.repeat(8)}end`, 'Synthetic bracket'].map((stem, i) => ({
  name: `${stem}.gcode.3mf`, path: `sdcard/${stem}.gcode.3mf`, size: 4096 + i, modified: `2025-01-0${3 - i}T00:00:00Z`,
  folder: false, read_only: true,
}));

const job = { id: jobId, device_id: id, device_job_id: 'task:1', state: 'PRINTING' };
const device = {
  id, name: 'Synthetic X1 Carbon', connected: true, firmware: '01.12.01.00', driver: 'synthetic', kind: 'printer',
  vendor: 'Bambu Lab', model: 'X1 Carbon', retired: false, capability_epoch: 1, actions: ['observe', 'operate'],
  verbs: ['core.command.pause_print', 'core.command.resume_print', 'core.command.stop_print'],
};
// The printer starts or stops printing; the page only learns of it from its next read.
function setPrinting(on) {
  device.job = on ? { ...job, running: true } : null;
  device.state = {
    '/bambu/dispatch_enabled': true, '/bambu/controls_enabled': true, '/bambu/print_error': 0,
    '/bambu/hms': hms[params.get('hms')] ?? [], '/state': on ? 'PRINTING' : 'IDLE',
    '/bambu/gcode_state': on ? 'RUNNING' : 'IDLE',
    ...(on ? { '/job/id': 'task:1', '/bambu/control_token': 'a'.repeat(32) } : {}),
  };
}
setPrinting(params.get('state') === 'printing');

const calls = [];
const json = (body, type = 'application/json', status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': type } });
const transport = {
  pandaCamera: () => json({ enabled: true }, 'application/vnd.panda.camera+json'),
  pandaJobThumbnail: () => json({ job_id: jobId, device_job_id: 'task:1', current: true, thumbnail_png: png }),
  pandaDispatchReview: ({ body }) => json({
    token: 'b'.repeat(32), path: body.path, sha256: 'c'.repeat(64), thumbnail_png: png,
    size: files.find(file => `/${file.path}` === body.path).size,
    slice: { plate: 1, model: 'Bambu Lab X1 Carbon', nozzle: '0.4', filaments: [
      { id: 1, material: 'PLA', color: '#112233' }] },
    sources: ['A1', 'A2'].map(label => ({ label, material: 'PLA', color: '#112233' })),
  }),
  // Held open until the test releases it with a refusal, which the page must report as an uncertain outcome.
  pandaDispatchStart: () => new Promise(resolve => fixture.release = () => resolve(json({}, undefined, 503))),
};
const methods = {
  // Fresh copies, as from a server: a later change never reaches an object the page already holds.
  listDevices: () => ({ items: [structuredClone(device)], offset: 0, total: 1, limit: 100 }),
  getDevice: () => structuredClone(device),
  getDeviceJobs: () => ({ current: device.job ? { ...job } : null }),
  listDeviceStorages: () => ({ reported: true, items: [
    { mountpoint: '/sdcard', name: 'sdcard', read_only: false, type: 'Bambu local storage' }] }),
  listDeviceFiles: () => ({
    directory: { name: 'sdcard', path: 'sdcard', folder: true, read_only: false, size: 0 }, items: files,
  }),
  getDeviceFileThumbnail({ query }) {
    // Held on request, so that the test can fail a slow preview after the user has moved on to a print.
    if (fixture.holdPreview) {
      return new Promise((_, reject) => fixture.failPreview = () => reject(new Error('synthetic preview failure')));
    }
    return new Response(Uint8Array.from(atob(png), c => c.charCodeAt(0)), {
      headers: { 'Content-Type': 'image/png', ETag: `"${query.size}-${query.modified}"` },
    });
  },
};
// Anything not listed above (commands, uploads, transfers) is recorded as unexpected and refused.
const client = new Proxy({
  transport: {
    async call(operation, request) {
      calls.push(operation.id === 'pandaCamera' && request.query ? 'cameraLive'
        : transport[operation.id] ? operation.id : 'unexpected');
      return transport[operation.id](request);
    },
  },
}, {
  get: (target, name) => target[name] ?? (async request => {
    calls.push(methods[name] ? name : 'unexpected');
    return methods[name](request);
  }),
});

const host = {
  self: 'driver:synthetic', namespace: 'test.synthetic.panda', client, signal: new AbortController().signal,
  t: (key, values) => (strings[key] ?? key).replace(/\{(\w+)\}/g, (all, name) => values?.[name] ?? all),
};

const shown = el => el.checkVisibility({ visibilityProperty: true }) && el.getBoundingClientRect().width > 0;
const all = selector => [...document.querySelectorAll(selector)].filter(shown);
window.fixture = {
  calls, files, setPrinting,
  all,
  row: index => [...document.querySelectorAll('[role=radiogroup] label')]
    .find(label => label.textContent.includes(files[index].name)),
  button: key => all('button').find(b => b.textContent.trim() === strings[key] || b.ariaLabel === strings[key]),
  // Visible anywhere on the page: a start's outcome may move out of the print panel when the file changes.
  says: key => document.querySelector('main').innerText.includes(strings[key]),
  box: selector => all(selector)[0]?.getBoundingClientRect(),
  // Where a real pointer would hit the element, or null if something covers it or it sits outside the viewport.
  point(el) {
    el.scrollIntoView({ block: 'center', inline: 'nearest' });
    const { x, y, width, height } = el.getBoundingClientRect();
    const at = { x: x + width / 2, y: y + height / 2 };
    const hit = document.elementFromPoint(at.x, at.y);
    return hit && (el.contains(hit) || hit.closest('label')?.contains(el)) ? at : null;
  },
  overflow: () => Math.max(document.documentElement.scrollWidth - innerWidth,
    ...[...document.querySelectorAll('main > *')].map(el => el.scrollWidth - el.clientWidth)),
};

register({
  ...host,
  register: {
    page: (_, page) => mount(anchor => page(anchor), { target: document.querySelector('main') }),
    cameraView: () => {},
  },
});
