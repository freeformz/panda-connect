const MAX_BYTES = 16 << 20;
const TEMPORARY_PREFIX = '.pcl-incoming/';
const DESTINATION_PREFIX = 'sdcard/';
const DEADLINE_MS = 90_000;
const STATES = new Set(['queued', 'sending', 'done', 'failed', 'cancelled', 'interrupted']);
const ERROR_CODES = new Set([
  'uploadInvalid', 'uploadCollision', 'uploadUnavailable', 'uploadForbidden',
  'uploadFailed', 'uploadCancelled', 'uploadUncertain',
]);

class UploadError extends Error {
  constructor(code) {
    super(code);
    this.code = code;
  }
}

function fail(code) {
  throw new UploadError(ERROR_CODES.has(code) ? code : 'uploadUnavailable');
}

function abort(error, signal) {
  return signal?.aborted || error?.name === 'AbortError' || error?.code === 'ABORT_ERR';
}

function protocolCode(error) {
  const problem = error?.problem ?? error?.body;
  return error?.code ?? problem?.code;
}

function status(error) {
  const problem = error?.problem ?? error?.body;
  return error?.status ?? problem?.status;
}

function classify(error, afterAction = false) {
  const code = protocolCode(error);
  const http = status(error);
  if ([401, 403].includes(http) || code === 'core.auth/ACCESS_DENIED') return 'uploadForbidden';
  if (['core.storage/FILE_NAME_TAKEN', 'core.storage/FOLDER_NAME_TAKEN',
    'core.printer/FILE_NAME_TAKEN'].includes(code)) return 'uploadCollision';
  if (['core.validation/BODY_TOO_LARGE', 'core.validation/UPLOAD_TOO_LARGE',
    'core.storage/NOT_A_PRINT_FILE', 'core.storage/UNSUPPORTED_EXTENSION',
    'core.validation/INVALID_ARGUMENT'].includes(code) || [400, 413, 415, 422].includes(http)) {
    return 'uploadInvalid';
  }
  if (code === 'core.printer/NOT_FOUND' || code === 'core.printer/SESSION_ENDED'
      || code === 'core.printer/CAPABILITY_NOT_SUPPORTED' || [404, 408, 502, 503, 504].includes(http)) {
    return afterAction ? 'uploadUncertain' : 'uploadUnavailable';
  }
  if (code === 'core.printer/TRANSFER_REFUSED' || code === 'core.printer/TRANSFER_FAILED') {
    return afterAction ? 'uploadUncertain' : 'uploadFailed';
  }
  return afterAction ? 'uploadUncertain' : 'uploadUnavailable';
}

function sendFailure(error) {
  const code = classify(error);
  return ['uploadCollision', 'uploadForbidden', 'uploadInvalid'].includes(code)
    ? code : 'uploadUncertain';
}

function validName(name) {
  if (typeof name !== 'string' || !name || name.length > 128 || name.startsWith('.')
      || !name.endsWith('.gcode.3mf') || name.includes('/') || name.includes('\\')) return false;
  for (const c of name) {
    if (!/[A-Za-z0-9 ._()-]/.test(c)) return false;
  }
  const stem = name.slice(0, -'.gcode.3mf'.length);
  if (!stem || stem.startsWith(' ') || stem.endsWith(' ') || stem.endsWith('.') || stem.includes('..')) return false;
  let reserved = stem.toUpperCase().replace(/[ .]+$/, '');
  const dot = reserved.indexOf('.');
  if (dot >= 0) reserved = reserved.slice(0, dot).replace(/[ .]+$/, '');
  return !new Set(['CON', 'PRN', 'AUX', 'NUL', ...Array.from({ length: 9 }, (_, i) => `COM${i + 1}`),
    ...Array.from({ length: 9 }, (_, i) => `LPT${i + 1}`)]).has(reserved);
}

export function validFile(file) {
  return file !== null && (typeof file === 'object' || typeof file === 'function')
    && validName(file.name) && Number.isSafeInteger(file.size) && file.size > 0 && file.size <= MAX_BYTES;
}

function report(progress, phase, sent, total) {
  try { progress?.({ phase, sent, total }); } catch { /* presentation cannot alter transfer state */ }
}

function wait(ms, signal) {
  return new Promise((resolve, reject) => {
    const done = () => { clearTimeout(timer); signal.removeEventListener('abort', cancel); resolve(); };
    const cancel = () => { clearTimeout(timer); signal.removeEventListener('abort', cancel); reject(new DOMException('Cancelled', 'AbortError')); };
    const timer = setTimeout(done, ms);
    if (signal.aborted) cancel();
    else signal.addEventListener('abort', cancel, { once: true });
  });
}

function validTransfer(row, id, destination, storage, source, size) {
  return row !== null && typeof row === 'object' && typeof id === 'string' && /^[A-Za-z0-9_-]{1,128}$/.test(id)
    && row.transfer_id === id && row.path === destination && row.storage === storage && row.source === source
    && typeof row.started_at === 'string' && row.warning === undefined && STATES.has(row.state)
    && Number.isSafeInteger(row.bytes_total) && row.bytes_total === size
    && Number.isSafeInteger(row.bytes_sent) && row.bytes_sent >= 0 && row.bytes_sent <= size;
}

function settled(row, size) {
  return row.state === 'done' && row.bytes_sent === size && row.reason === undefined
    && typeof row.ended_at === 'string' && Date.parse(row.ended_at) >= Date.parse(row.started_at);
}

function matchingTransfer(page, id, destination, storage, source, size) {
  if (page === null || typeof page !== 'object' || !Array.isArray(page.items)) fail('uploadUncertain');
  // The host generates a unique temporary source. A duplicate source or a contradictory transfer ID cannot be
  // mistaken for an absent history row, even when the destination differs.
  const rows = page.items.filter(row => row && (row.source === source || id !== undefined && row.transfer_id === id));
  if (rows.length > 1) fail('uploadUncertain');
  const row = rows[0];
  if (row === undefined) return undefined;
  if (!validTransfer(row, row.transfer_id, destination, storage, source, size)
      || id !== undefined && row.transfer_id !== id) fail('uploadUncertain');
  return row;
}

function validSaved(saved, storage, name, size) {
  if (saved === null || typeof saved !== 'object' || saved.storage !== undefined && saved.storage !== storage
      || saved.bytes !== size || saved.temporary !== true || typeof saved.path !== 'string'
      || !saved.path.startsWith(TEMPORARY_PREFIX)) return false;
  const relative = saved.path.slice(TEMPORARY_PREFIX.length);
  const slash = relative.indexOf('/');
  return slash > 0 && relative.slice(slash + 1) === name
    && /^[0-9]+-[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(relative.slice(0, slash));
}

async function stopAndConfirm(client, deviceId, id, destination, storage, source, size) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 2_000);
  try {
    await client.stopDeviceTransfer({ path: { device_id: deviceId, transfer_id: id } }, controller.signal);
    for (;;) {
      if (controller.signal.aborted) return 'uploadUncertain';
      const page = await client.listDeviceTransfers({ path: { device_id: deviceId } }, controller.signal).catch(() => undefined);
      if (page === undefined) return 'uploadUncertain';
      const row = matchingTransfer(page, id, destination, storage, source, size);
      if (row?.state === 'cancelled') return 'uploadCancelled';
      if (row?.state === 'failed') return 'uploadFailed';
      if (row?.state === 'done' || row?.state === 'interrupted') return 'uploadUncertain';
      await wait(250, controller.signal).catch(() => {});
    }
  } catch { return 'uploadUncertain'; }
  finally { clearTimeout(timer); controller.abort(); }
}

async function discoverAndStop(client, deviceId, destination, storage, source, size) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 2_000);
  try {
    for (;;) {
      if (controller.signal.aborted) return 'uploadUncertain';
      const page = await client.listDeviceTransfers({ path: { device_id: deviceId } }, controller.signal).catch(() => undefined);
      if (page === undefined) return 'uploadUncertain';
      const row = matchingTransfer(page, undefined, destination, storage, source, size);
      if (row) {
        if (row.state === 'done' || row.state === 'interrupted') return 'uploadUncertain';
        if (row.state === 'failed') return 'uploadFailed';
        if (row.state === 'cancelled') return 'uploadCancelled';
        return stopAndConfirm(client, deviceId, row.transfer_id, destination, storage, source, size);
      }
      await wait(100, controller.signal).catch(() => {});
    }
  } finally { clearTimeout(timer); controller.abort(); }
}

function methods(client) {
  return typeof client.listStorages === 'function' && typeof client.uploadStorageObject === 'function'
    && typeof client.sendDeviceFile === 'function' && typeof client.listDeviceTransfers === 'function'
    && typeof client.stopDeviceTransfer === 'function';
}

export async function uploadSlice(host, printer, file, signal, progress, inspect) {
  if (!host?.client || typeof inspect !== 'function' || typeof printer?.id !== 'string' || !printer.id || !validFile(file)) {
    fail('uploadInvalid');
  }
  if (signal?.aborted || host.signal?.aborted) fail('uploadCancelled');
  if (typeof AbortSignal?.any !== 'function' || !methods(host.client)) fail('uploadUnavailable');

  const pinned = { ...printer };
  const printerId = pinned.id;
  const name = file.name;
  const size = file.size;
  const destination = `${DESTINATION_PREFIX}${name}`;
  const deadline = new AbortController();
  const operation = AbortSignal.any([signal, host.signal, deadline.signal].filter(Boolean));
  const timer = setTimeout(() => deadline.abort(), DEADLINE_MS);
  let action = false;
  let sendStarted = false;
  let terminal = false;
  let inconsistent = false;
  let transferId;
  let staged;
  let storage;

  const fresh = async () => {
    const result = await inspect(host, pinned, operation);
    operation.throwIfAborted();
    if (result === null || typeof result !== 'object' || result.writable !== true || !Array.isArray(result.files)) {
      fail('uploadForbidden');
    }
    for (const row of result.files) {
      if (row === null || typeof row !== 'object' || typeof row.name !== 'string' || typeof row.path !== 'string'
          || row.path !== `${DESTINATION_PREFIX}${row.name}` || !Number.isSafeInteger(row.size) || row.size < 0
          || row.printerId !== undefined && row.printerId !== printerId) fail('uploadUncertain');
      if (row.name.toLowerCase() === name.toLowerCase()) fail('uploadCollision');
    }
  };

  try {
    report(progress, 'checking', 0, size);
    try { await fresh(); } catch (error) {
      if (error instanceof UploadError || abort(error, operation)) throw error;
      throw new UploadError(classify(error));
    }
    let page;
    try { page = await host.client.listStorages({}, operation); } catch (error) {
      if (abort(error, operation)) throw error;
      fail(classify(error));
    }
    if (!Array.isArray(page?.items)) fail('uploadUnavailable');
    const candidates = page.items.filter(item => item && typeof item.name === 'string' && item.name
      && item.write === true && Array.isArray(item.allowed_extensions)
      && item.allowed_extensions.every(extension => typeof extension === 'string')
      && (item.allowed_extensions.length === 0 || item.allowed_extensions.includes('.3mf')));
    if (candidates.length !== 1) fail('uploadUnavailable');
    storage = candidates[0];

    report(progress, 'staging', 0, size);
    operation.throwIfAborted();
    action = true;
    staged = await host.client.uploadStorageObject({
      path: { storage: storage.name }, query: { path: name, temporary: true }, body: file,
      onProgress: sent => report(progress, 'staging', Number.isSafeInteger(sent) ? Math.max(0, Math.min(size, sent)) : 0, size),
    }, operation);
    if (!validSaved(staged, storage.name, name, size)) fail('uploadUncertain');
    report(progress, 'staging', size, size);

    report(progress, 'checking', 0, size);
    try { await fresh(); } catch (error) {
      if (error instanceof UploadError || abort(error, operation)) throw error;
      throw new UploadError(classify(error, true));
    }
    report(progress, 'sending', 0, size);
    operation.throwIfAborted();
    // Stock beta.4 keeps this POST open until completion, but disconnecting does not stop the transfer. Observe the
    // exact temporary source while waiting, so Cancel can target the right transfer before the receipt arrives.
    sendStarted = true;
    const sendPromise = host.client.sendDeviceFile({
      path: { device_id: printerId },
      body: { storage: storage.name, source: staged.path, path: destination, replace: false, keep_both: false },
    }, operation).then(value => ({ ok: true, value }), error => ({ ok: false, error }));
    let durableDone = false;
    let receipt;
    for (;;) {
      operation.throwIfAborted();
      const first = await Promise.race([
        sendPromise,
        wait(250, operation).then(() => ({ tick: true })),
      ]);
      if (!first.tick) {
        receipt = first;
        break;
      }
      const pollController = new AbortController();
      const pollSignal = AbortSignal.any([operation, pollController.signal]);
      const poll = host.client.listDeviceTransfers({ path: { device_id: printerId } }, pollSignal)
        .then(pageValue => ({ page: pageValue }), error => ({ error }));
      const result = await Promise.race([sendPromise, poll]);
      if (result.ok !== undefined) {
        pollController.abort();
        await poll;
        receipt = result;
        break;
      }
      if (result.error) {
        pollController.abort();
        await poll;
        if (abort(result.error, operation)) throw result.error;
        continue;
      }
      let row;
      try {
        row = matchingTransfer(result.page, transferId, destination, storage.name, staged.path, size);
      } catch {
        // A contradictory observation prevents a success claim. Stay attached to the POST for cancellation.
        inconsistent = true;
        continue;
      }
      if (!row) continue;
      transferId = row.transfer_id;
      if (row.state === 'sending' || row.state === 'queued') {
        if (terminal) inconsistent = true;
        report(progress, 'sending', row.bytes_sent, size);
      } else {
        terminal = true;
        durableDone = settled(row, size);
        if (!durableDone) inconsistent = true;
        report(progress, 'verifying', row.bytes_sent, size);
      }
    }

    if (!receipt.ok) {
      if (abort(receipt.error, operation)) throw receipt.error;
      fail(terminal || inconsistent ? 'uploadUncertain' : sendFailure(receipt.error));
    }
    terminal = true;
    const sentTransfer = receipt.value?.transfer;
    if (receipt.value === null || typeof receipt.value !== 'object' || receipt.value.path !== destination
        || !validTransfer(sentTransfer, sentTransfer?.transfer_id, destination, storage.name, staged.path, size)
        || !settled(sentTransfer, size)
        || inconsistent || transferId !== undefined && transferId !== sentTransfer.transfer_id) fail('uploadUncertain');
    transferId = sentTransfer.transfer_id;
    if (!durableDone) report(progress, 'verifying', 0, size);
    const finalPage = await host.client.listDeviceTransfers({ path: { device_id: printerId } }, operation);
    const finalRow = matchingTransfer(finalPage, transferId, destination, storage.name, staged.path, size);
    // The beta.4 HTTP POST returns a settled record. Without a transfer history projection, GET lists only active
    // transfers, so the completed one can already be absent. Never ignore a contradictory row. Page.svelte also
    // requires a fresh directory listing with this exact name and size before showing completion.
    if (finalRow && !settled(finalRow, size)) fail('uploadUncertain');
    operation.throwIfAborted();
    report(progress, 'verifying', size, size);
  } catch (error) {
    if (error instanceof UploadError) throw error;
    if (abort(error, operation)) {
      if (terminal || inconsistent) fail('uploadUncertain');
      if (sendStarted) {
        const result = transferId === undefined
          ? await discoverAndStop(host.client, printerId, destination, storage.name, staged.path, size)
          : await stopAndConfirm(host.client, printerId, transferId, destination, storage.name, staged.path, size);
        fail(deadline.signal.aborted ? 'uploadUncertain' : result);
      }
      if (action) fail('uploadUncertain');
      fail(deadline.signal.aborted ? 'uploadUnavailable' : 'uploadCancelled');
    }
    fail(classify(error, action));
  } finally {
    clearTimeout(timer);
    deadline.abort();
  }
}
