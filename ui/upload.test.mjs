import test from 'node:test';
import assert from 'node:assert/strict';
import { uploadSlice, validFile } from './upload.js';

const printer = { id: 'printer-1' };
const file = { name: 'widget.gcode.3mf', size: 12 };
const source = '.pcl-incoming/1700000000-123e4567-e89b-42d3-a456-426614174000/widget.gcode.3mf';
const started = '2025-01-01T00:00:00Z';

function transfer(state = 'done', bytesSent = 12, id = 'transfer-1') {
  return {
    transfer_id: id, path: 'sdcard/widget.gcode.3mf', storage: 'local', source,
    started_at: started, bytes_total: 12, bytes_sent: bytesSent, state,
    ...(state === 'done' ? { ended_at: '2025-01-01T00:00:01Z' } : {}),
  };
}

function makeHost(overrides = {}) {
  const calls = [];
  const client = {
    listStorages: async (...args) => {
      calls.push(['storages', ...args]);
      return { items: [{ name: 'local', write: true, allowed_extensions: ['.3mf'] }] };
    },
    uploadStorageObject: async (...args) => {
      calls.push(['stage', ...args]);
      return { path: source, bytes: 12, temporary: true };
    },
    sendDeviceFile: async (...args) => {
      calls.push(['send', ...args]);
      return { path: 'sdcard/widget.gcode.3mf', transfer: transfer() };
    },
    listDeviceTransfers: async (...args) => {
      calls.push(['transfers', ...args]);
      return { items: [transfer()] };
    },
    stopDeviceTransfer: async (...args) => { calls.push(['stop', ...args]); },
    ...overrides,
  };
  return { host: { client }, calls };
}

const inspect = async () => ({ writable: true, files: [] });

test('picker validation uses the same extension and size rules as upload', () => {
  assert.equal(validFile({ name: 'widget.gcode.3mf', size: 12 }), true);
  assert.equal(validFile({ name: 'widget.3mf', size: 12 }), false);
  assert.equal(validFile({ name: 'widget.gcode.3mf', size: (16 << 20) + 1 }), false);
  assert.equal(validFile({ name: 'widget.gcode.3mf', size: 0 }), false);
});

test('stages once, sends once, and confirms the exact settled transfer', async () => {
  const { host, calls } = makeHost();
  const updates = [];
  assert.equal(await uploadSlice(host, printer, file, undefined, update => updates.push(update), inspect), undefined);
  assert.equal(calls.filter(call => call[0] === 'stage').length, 1);
  assert.equal(calls.filter(call => call[0] === 'send').length, 1);
  assert.deepEqual(calls.find(call => call[0] === 'send')[1].body, {
    storage: 'local', source, path: 'sdcard/widget.gcode.3mf', replace: false, keep_both: false,
  });
  assert.equal(updates.at(-1).phase, 'verifying');
  assert.equal(updates.at(-1).sent, 12);
});

test('maps a known collision without leaking transport details', async () => {
  const { host } = makeHost({
    uploadStorageObject: async () => {
      throw Object.assign(new Error('private detail'), { code: 'core.storage/FILE_NAME_TAKEN' });
    },
  });
  await assert.rejects(uploadSlice(host, printer, file, undefined, undefined, inspect), error => {
    assert.equal(error.code, 'uploadCollision');
    assert.equal(error.message, 'uploadCollision');
    return true;
  });
});

test('rejects a settlement for another transfer as uncertain', async () => {
  const { host } = makeHost({ listDeviceTransfers: async () => ({ items: [transfer('done', 12, 'other')] }) });
  const pending = uploadSlice(host, printer, file, undefined, undefined, inspect);
  await assert.rejects(pending, error => error.code === 'uploadUncertain');
});

test('finds an in-flight transfer and stops it before a send receipt', async () => {
  const controller = new AbortController();
  let stopped = false;
  let stopCalls = 0;
  const { host } = makeHost({
    sendDeviceFile: async () => new Promise(() => {}),
    listDeviceTransfers: async () => ({ items: [transfer(stopped ? 'cancelled' : 'sending', 1)] }),
    stopDeviceTransfer: async () => { stopCalls++; stopped = true; },
  });
  const pending = uploadSlice(host, printer, file, controller.signal, undefined, inspect);
  setTimeout(() => controller.abort(), 20);
  await assert.rejects(pending, error => error.code === 'uploadCancelled');
  assert.equal(stopCalls, 1);
});

test('keeps a late orphan uncertain when no matching transfer ID appears', async () => {
  const controller = new AbortController();
  let stopCalls = 0;
  const { host } = makeHost({
    sendDeviceFile: async () => new Promise(() => {}),
    listDeviceTransfers: async () => ({ items: [] }),
    stopDeviceTransfer: async () => { stopCalls++; },
  });
  const pending = uploadSlice(host, printer, file, controller.signal, undefined, inspect);
  setTimeout(() => controller.abort(), 20);
  await assert.rejects(pending, error => error.code === 'uploadUncertain');
  assert.equal(stopCalls, 0);
});

test('does not accept a durable done row when the late receipt fails', async () => {
  let rejectSend;
  const { host } = makeHost({
    sendDeviceFile: async () => new Promise((_, reject) => { rejectSend = reject; }),
    listDeviceTransfers: async () => {
      setTimeout(() => rejectSend(new Error('late')), 10);
      return { items: [transfer('done')] };
    },
  });
  await assert.rejects(uploadSlice(host, printer, file, undefined, undefined, inspect), error => {
    assert.equal(error.code, 'uploadUncertain');
    return true;
  });
});

test('rejects a suspicious temporary path without sending', async () => {
  const { host, calls } = makeHost({
    uploadStorageObject: async () => ({ path: '.pcl-incoming/widget.gcode.3mf', bytes: 12, temporary: true }),
  });
  await assert.rejects(uploadSlice(host, printer, file, undefined, undefined, inspect), error => {
    assert.equal(error.code, 'uploadUncertain');
    return true;
  });
  assert.equal(calls.filter(call => call[0] === 'send').length, 0);
});

test('rejects a root listing for another pinned printer', async () => {
  const { host, calls } = makeHost();
  const other = async () => ({ writable: true, files: [{
    printerId: 'printer-2', name: 'other.gcode.3mf', path: 'sdcard/other.gcode.3mf', size: 1,
  }] });
  await assert.rejects(uploadSlice(host, printer, file, undefined, undefined, other), error => {
    assert.equal(error.code, 'uploadUncertain');
    return true;
  });
  assert.equal(calls.length, 0);
});

test('stale history for the same destination neither blocks nor redirects cancellation', async () => {
  const controller = new AbortController();
  const stops = [];
  const old = { ...transfer('done', 12, 'stale'), source: '.pcl-incoming/old/widget.gcode.3mf' };
  const { host } = makeHost({
    sendDeviceFile: async () => new Promise(() => {}),
    listDeviceTransfers: async () => ({ items: [old, transfer(stops.length ? 'cancelled' : 'sending', 4)] }),
    stopDeviceTransfer: async ({ path }) => stops.push(path),
  });
  const pending = uploadSlice(host, printer, file, controller.signal, update => {
    if (update.phase === 'sending' && update.sent === 4) controller.abort();
  }, inspect);
  await assert.rejects(pending, { code: 'uploadCancelled' });
  assert.deepEqual(stops, [{ device_id: printer.id, transfer_id: 'transfer-1' }]);
});

test('cancel never targets an ambiguous source', async () => {
  const controller = new AbortController();
  const { host, calls } = makeHost({
    sendDeviceFile: async () => { controller.abort(); throw controller.signal.reason; },
    listDeviceTransfers: async () => ({ items: [transfer('sending', 1), transfer('sending', 1, 'extra')] }),
    stopDeviceTransfer: async () => calls.push(['unsafe-stop']),
  });
  await assert.rejects(uploadSlice(host, printer, file, controller.signal, undefined, inspect), { code: 'uploadUncertain' });
  assert.equal(calls.some(([method]) => method === 'unsafe-stop'), false);
});

test('read-only and ambiguous staging choices never copy bytes', async () => {
  for (const write of [false, true]) {
    const { host, calls } = makeHost({
      listStorages: async () => ({ items: ['a', 'b'].map(name => ({ name, write, allowed_extensions: ['.3mf'] })) }),
    });
    await assert.rejects(uploadSlice(host, printer, file, undefined, undefined, inspect), { code: 'uploadUnavailable' });
    assert.deepEqual(calls, []);
  }
});

test('existing Unicode paths are browsable, but incoming case aliases are refused before staging', async () => {
  const { host, calls } = makeHost();
  const listing = name => ({ name, size: 1234, path: `sdcard/${name}`, printerId: printer.id });
  const files = [listing('Ä.GCODE.3MF')];
  await uploadSlice(host, printer, file, undefined, undefined, async () => ({ files, writable: true }));
  files.push(listing('WIDGET.GCODE.3MF'));
  await assert.rejects(uploadSlice(host, printer, file, undefined, undefined,
    async () => ({ files, writable: true })), { code: 'uploadCollision' });
  assert.equal(calls.filter(([method]) => method === 'stage').length, 1);
});

test('beta.4 can omit completed rows; only an exact settled receipt suffices for the transfer leg', async () => {
  const receipt = transfer();
  const { host } = makeHost({
    sendDeviceFile: async () => ({ path: receipt.path, transfer: receipt }),
    listDeviceTransfers: async () => ({ items: [] }),
  });
  await uploadSlice(host, printer, file, undefined, undefined, inspect);
  for (const bad of [{ ended_at: undefined }, { ended_at: 'invalid' }, { ended_at: '2024-12-31T00:00:00Z' },
    { warning: 'unconfirmed' }, { bytes_sent: 11 }, { state: 'sending' }, { reason: 'failed' }]) {
    Object.assign(receipt, transfer(), { reason: undefined, warning: undefined }, bad);
    await assert.rejects(uploadSlice(host, printer, file, undefined, undefined, inspect), { code: 'uploadUncertain' });
  }
});

test('a contradictory record is not missing history', async () => {
  for (const change of [{ source: 'other' }, { storage: 'elsewhere' }, { path: 'sdcard/other.gcode.3mf' },
    { state: 'sending' }, { state: 'failed' }, { bytes_sent: 1 }, { warning: 'unknown' }]) {
    const { host } = makeHost({ listDeviceTransfers: async () => ({ items: [{ ...transfer(), ...change }] }) });
    await assert.rejects(uploadSlice(host, printer, file, undefined, undefined, inspect), { code: 'uploadUncertain' });
  }
});
