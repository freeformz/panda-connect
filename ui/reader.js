// Only the stock module host's session client. Its generated GETs encode path and query parameters for us.
const header = { 'Cache-Control': 'no-cache, no-store' };
const maxArchive = 16 << 20;
const maxPNG = 512 << 10;
const names = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' });

class ReadError extends Error {
  constructor(code) {
    super(code);
    this.code = code;
  }
}

function fail(code = 'unavailable') {
  throw new ReadError(code);
}

// The SDK throws ApiError for HTTP problems. Files also answers 200 with an embedded ListingFault.
// Never expose the server's text, parameters, trace, or the transport error to the page.
function fault(error) {
  const problem = error?.problem ?? error?.body;
  const status = error?.status ?? problem?.status;
  const code = error?.code ?? problem?.code;
  const detail = error?.detail ?? problem?.detail;
  if ([401, 403].includes(status) || code === 'core.auth/ACCESS_DENIED') fail('forbidden');
  if ([408, 504].includes(status) || code === 'core.printer/LISTING_UNFINISHED') fail('timeout');
  if (code === 'core.printer/CAPABILITY_NOT_SUPPORTED') fail('disabled');
  if (code === 'core.printer/SESSION_ENDED' || code === 'core.printer/NOT_FOUND') fail('offline');
  if (code === 'core.storage/NO_THUMBNAIL') fail('noPreview');
  if (code === 'core.printer/LISTING_REFUSED') {
    if (detail === 'printer storage operation timed out') fail('timeout');
    if (detail === 'directory listing is too large' || detail === 'directory has too many entries') {
      fail('listingTooLarge');
    }
    if (detail === 'file size changed while it was being read' || detail === 'path not found on printer'
        || detail === 'card changed during storage operation') fail('changed');
  }
  fail();
}

// Bound the entire operation, including polling and the raw image body. The host also ends on sign-out.
async function read(host, signal, seconds, operation) {
  const deadline = new AbortController();
  const stop = AbortSignal.any([signal, host?.signal, deadline.signal].filter(Boolean));
  const timer = setTimeout(() => deadline.abort(), seconds * 1000);
  let abort;
  try {
    stop.throwIfAborted();
    const cancelled = new Promise((_, reject) => {
      abort = () => reject(stop.reason);
      stop.addEventListener('abort', abort, { once: true });
    });
    const answer = await Promise.race([operation(stop), cancelled]);
    stop.throwIfAborted();
    return answer;
  } catch (error) {
    if (signal?.aborted || host?.signal?.aborted) throw new DOMException('Cancelled', 'AbortError');
    if (deadline.signal.aborted) fail('timeout');
    if (error instanceof ReadError) throw error;
    fault(error);
  } finally {
    clearTimeout(timer);
    stop.removeEventListener('abort', abort);
    deadline.abort(); // Also close any raw body rejected before consumption.
  }
}

// beta.4 mints canonical UUIDv4 device IDs. The driver is the installed instance name, not the module namespace.
function validPrinter(p) {
  return typeof p?.id === 'string' && /^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$/.test(p.id)
    && typeof p.name === 'string' && typeof p.connected === 'boolean' && typeof p.firmware === 'string';
}

function matches(host, p) {
  return validPrinter(p) && p.kind === 'printer' && !p.retired && p.vendor === 'Bambu Lab' && p.model === 'X1 Carbon'
    && typeof p.driver === 'string' && p.driver && host.self === `driver:${p.driver}`;
}

// Connect's default name includes the serial. Leave such labels empty for the picker to number locally.
function label({ name, id, serial, unit_uid }) {
  const identifiers = [id, serial, unit_uid].filter(value => typeof value === 'string' && value);
  return identifiers.some(value => name.toLowerCase().includes(value.toLowerCase())) ? '' : name.trim();
}

export async function listPrinters(host, signal) {
  return read(host, signal, 12, async stop => {
    const printers = new Map();
    let offset = 0;
    for (;;) {
      stop.throwIfAborted();
      const query = { model: ['X1 Carbon'], sort: 'id', limit: 100, offset };
      const page = await host.client.listDevices({ query, header }, stop);
      if (!Array.isArray(page.items) || page.offset !== offset || !Number.isSafeInteger(page.total)
          || page.total < offset + page.items.length || page.items.length > query.limit) fail();
      for (const p of page.items) {
        if (!matches(host, p)) continue;
        const { id, connected, firmware } = p;
        if (printers.has(id)) fail();
        printers.set(id, { id, name: label(p), connected, firmware });
      }
      offset += page.items.length;
      if (offset === page.total) return [...printers.values()];
      if (!page.items.length) fail();
    }
  });
}

export function compareSlices(a, b, sort) {
  if (sort === 'dateDesc' || sort === 'dateAsc') {
    const aDate = a.modified;
    const bDate = b.modified;
    if (aDate === undefined && bDate !== undefined) return 1;
    if (aDate !== undefined && bDate === undefined) return -1;
    if (aDate !== bDate) {
      // Validated timestamps are canonical UTC at whole seconds, so their strings sort chronologically.
      const order = aDate < bDate ? -1 : 1;
      return sort === 'dateDesc' ? -order : order;
    }
    return names.compare(a.name, b.name);
  }
  if (sort === 'sizeDesc' && a.size !== b.size) return b.size - a.size;
  if (sort === 'sizeAsc' && a.size !== b.size) return a.size - b.size;
  return names.compare(a.name, b.name) * (sort === 'nameDesc' ? -1 : 1);
}

function validSlice({ name, path, size, modified }) {
  // Match ValidX1CSegment and x1cSliceName. No decoding, normalization, aliases or case corrections.
  if (typeof name !== 'string' || name.length > 255 || name.startsWith('.') || name !== name.trim()
      || !/\.gcode\.3mf$/i.test(name)
      || /[\/\\%:;?*"<>|\[\]{}\p{Cc}\p{Cs}]/u.test(name) || new TextEncoder().encode(name).length > 255
      || path !== `sdcard/${name}` || !Number.isSafeInteger(size) || size < 0) return false;
  if (modified === undefined) return true;
  const time = typeof modified === 'string' && Date.parse(modified);
  return time > 0 && time % 1000 === 0 && new Date(time).toISOString().replace('.000Z', 'Z') === modified;
}

function slices(printerId, { directory, items }) {
  if (directory?.name !== 'sdcard' || directory.path !== 'sdcard' || directory.folder !== true
      || typeof directory.read_only !== 'boolean' || directory.size !== 0 || !Array.isArray(items)) fail();
  if (items.length > 1000) fail('listingTooLarge');
  const seen = new Set();
  const files = items.map(row => {
    if (row.folder !== false || row.read_only !== true || !validSlice(row)) fail();
    const { name, path, size, modified } = row;
    const key = name.toLowerCase();
    if (seen.has(key)) fail();
    seen.add(key);
    const file = { printerId, name, path, size };
    if (modified !== undefined) file.modified = modified;
    return file;
  });
  return { files, writable: directory.read_only === false };
}

async function freshRoot(host, printer, signal) {
  const selected = { ...printer };
  if (!validPrinter(selected)) fail('unsupported');
  const path = { device_id: selected.id };
  const device = await host.client.getDevice({ path, header }, signal);
  signal.throwIfAborted();
  if (!matches(host, device) || device.id !== path.device_id) fail('unsupported');
  if (!device.connected) fail('offline');
  if (!Array.isArray(device.actions) || !device.actions.includes('operate')) fail('forbidden');
  if (device.firmware !== '01.12.01.00') fail('unsupported');

  // Capabilities overstate what the session permits. Only this driver's actual, reported response can say no card.
  const storage = await host.client.listDeviceStorages({ path, header, query: { refresh: true } }, signal);
  signal.throwIfAborted();
  if (storage.reported !== true || !Array.isArray(storage.items)) fail();
  if (!storage.items.length) fail('noCard');
  const [card] = storage.items;
  if (storage.items.length !== 1 || card.mountpoint !== '/sdcard' || card.name !== 'sdcard'
      || typeof card.read_only !== 'boolean' || card.type !== 'Bambu local storage') fail();

  // Refresh starts or joins one read. Ignore all held rows while it runs. beta.4 marks even a *completed* poll
  // stale because that GET reads the result from memory. Never accept stale on the initial refresh or on failure.
  for (let attempt = 0; attempt <= 30; attempt++) {
    signal.throwIfAborted();
    const query = { path: 'sdcard', refresh: attempt === 0 };
    const listing = await host.client.listDeviceFiles({ path, query, header }, signal);
    signal.throwIfAborted();
    if (listing.fault !== undefined) fault(listing.fault);
    if (listing.reading !== true) {
      if (listing.reading !== undefined && listing.reading !== false) fail();
      if (listing.stale !== undefined && (typeof listing.stale !== 'boolean' || listing.stale && !attempt)) fail();
      const result = slices(path.device_id, listing);
      return { ...result, writable: !card.read_only && result.writable };
    }
    await new Promise(resolve => {
      const done = () => {
        clearTimeout(wait);
        signal.removeEventListener('abort', done);
        resolve();
      };
      const wait = setTimeout(done, 400);
      signal.addEventListener('abort', done, { once: true });
    });
  }
  fail('timeout');
}

export async function listSlices(host, printer, signal) {
  return read(host, signal, 25, async stop => (await freshRoot(host, printer, stop)).files);
}

export async function inspect(host, printer, signal) {
  return read(host, signal, 25, async stop => {
    const root = await freshRoot(host, printer, stop);
    return { writable: root.writable, files: root.files };
  });
}

async function png(response, query, signal) {
  if (response.status !== 200 || response.redirected || response.headers.get('Content-Type') !== 'image/png') {
    fail('noPreview');
  }
  const tag = response.headers.get('ETag');
  if (tag !== `"${query.size}-${query.modified}"`) fail('changed');
  if (Number(response.headers.get('Content-Length')) > maxPNG) fail('noPreview');

  const bytes = new Uint8Array(maxPNG);
  let length = 0;
  const reader = response.body.getReader();
  try {
    for (;;) {
      signal.throwIfAborted();
      const { value, done } = await reader.read();
      if (done) break;
      if (length + value.length > maxPNG) fail('noPreview');
      bytes.set(value, length);
      length += value.length;
    }
  } finally {
    await reader.cancel();
  }
  // The driver already decodes the PNG. Also check the signature, IHDR bounds and end marker before display.
  const data = new DataView(bytes.buffer);
  if (length < 45 || data.getUint32(0) !== 0x89504e47 || data.getUint32(4) !== 0x0d0a1a0a
      || data.getUint32(8) !== 13 || data.getUint32(12) !== 0x49484452 || data.getUint32(length - 8) !== 0x49454e44) {
    fail('noPreview');
  }
  const width = data.getUint32(16), height = data.getUint32(20);
  if (!width || !height || width > 2048 || height > 2048 || width * height > 1_000_000) fail('noPreview');
  return new Blob([bytes.subarray(0, length)], { type: 'image/png' });
}

export async function loadPreview(host, printer, file, signal) {
  return read(host, signal, 37, async stop => {
    const selected = { ...file };
    if (!validSlice(selected) || selected.printerId !== printer?.id) fail('changed');
    if (selected.size > maxArchive) fail('tooLarge');
    if (!selected.size) fail('noPreview');
    const { files } = await freshRoot(host, printer, stop);
    const current = files.find(row => row.path === selected.path && row.printerId === selected.printerId);
    if (!current || current.size !== selected.size || current.modified !== selected.modified) fail('changed');
    const path = { device_id: current.printerId };
    const modified = current.modified ? Date.parse(current.modified) / 1000 : 0;
    const query = { path: current.path, size: current.size, modified };
    stop.throwIfAborted();
    const response = await host.client.getDeviceFileThumbnail({ path, query, header }, stop);
    return png(response, query, stop);
  });
}
