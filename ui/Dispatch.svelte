<script>
  import { onMount, untrack } from 'svelte';
  import { readDispatchSnapshot, reviewDispatch, startDispatch, thumbnailBlob } from './dispatch.js';

  let { host, printer, file, blocked = false, revokeReceipt = true, onLock = () => {}, onStarted = () => {} }
    = $props();
  const t = (key, params) => host.t(key, params);
  const defaultOptions = () => ({ timelapse: false, bed_leveling: true, flow_calibration: false });
  let snapshot = $state.raw(null);
  let review = $state.raw(null);
  let status = $state('');
  let busy = $state(false);
  let clearBed = $state(false);
  let reviewExpired = $state(false);
  let selections = $state({});
  let options = $state.raw(defaultOptions());
  let thumbnail = $state('');
  let expiryTimer;
  let generation = 0;
  let request;
  // Set by any block since the review began, so one that clears mid-request cannot revive it.
  let revoked = false;

  const eligible = $derived(!blocked && snapshot?.eligible === true);
  const ready = $derived(!blocked && review && !reviewExpired && clearBed
    && used.every(filament => selections[filament.id])
    && new Set(used.map(filament => selections[filament.id])).size === used.length);
  const used = $derived(review?.slice?.filaments ?? []);
  const sourceFor = filament => (review?.sources ?? []).filter(source => source.material === filament.material
    && (used.length === 1 || source.label !== 'external'));
  const basename = path => path?.split('/').at(-1) ?? '';
  const size = bytes => {
    const units = ['B', 'KiB', 'MiB', 'GiB'];
    let unit = 0;
    while (bytes >= 1024 && unit < units.length - 1) { bytes /= 1024; unit++; }
    return t('fileSize', { number: Math.round(bytes * 100) / 100, unit: units[unit] });
  };

  // The build plate confirmation applies to the choices shown when it was ticked.
  function setOption(key, checked) {
    options = { ...options, [key]: checked };
    clearBed = false;
  }

  function cancel() {
    if (busy) return;
    request?.abort();
    request = undefined;
    clearTimeout(expiryTimer);
    expiryTimer = undefined;
    review = null;
    reviewExpired = false;
    status = '';
    clearBed = false;
    selections = {};
    options = defaultOptions();
  }

  async function load() {
    const currentPrinter = printer;
    if (!currentPrinter?.id || !file) {
      snapshot = null;
      cancel();
      return;
    }
    const current = ++generation;
    request?.abort();
    request = new AbortController();
    const { signal } = request;
    snapshot = null;
    review = null;
    reviewExpired = false;
    clearBed = false;
    selections = {};
    options = defaultOptions();
    clearTimeout(expiryTimer);
    expiryTimer = undefined;
    status = 'dispatchChecking';
    try {
      const result = await readDispatchSnapshot(host, currentPrinter, signal);
      if (signal.aborted || current !== generation) return;
      snapshot = result;
      status = result.eligible ? '' : 'dispatchNotReady';
    } catch (error) {
      if (signal.aborted || current !== generation) return;
      status = ['dispatchForbidden', 'dispatchMalformed', 'dispatchUnsafe', 'dispatchUnavailable'].includes(error?.code)
        ? error.code : 'dispatchUnavailable';
    } finally {
      if (request?.signal === signal) request = undefined;
    }
  }

  async function inspect() {
    if (!eligible || busy || !file || host.signal.aborted) return;
    const currentPrinter = printer;
    const currentFile = file;
    const current = ++generation;
    request?.abort();
    request = new AbortController();
    const { signal } = request;
    busy = true;
    revoked = false;
    onLock(true);
    status = 'dispatchReviewing';
    try {
      const fresh = await readDispatchSnapshot(host, currentPrinter, signal);
      if (!fresh.eligible) throw Object.assign(new Error(), { code: 'dispatchUnsafe' });
      const result = await reviewDispatch(host, currentPrinter, currentFile, fresh, signal);
      if (signal.aborted || current !== generation) return;
      if (revoked || blocked) throw Object.assign(new Error(), { code: 'dispatchUnsafe' });
      snapshot = fresh;
      review = result;
      reviewExpired = false;
      clearTimeout(expiryTimer);
      expiryTimer = setTimeout(() => {
        reviewExpired = true;
        status = 'dispatchExpired';
        clearBed = false;
        selections = {};
        options = defaultOptions();
      }, 120_000);
      selections = Object.fromEntries(result.slice.filaments.map(filament => [filament.id, '']));
      clearBed = false;
      options = defaultOptions();
      status = '';
    } catch (error) {
      if (signal.aborted || current !== generation) return;
      status = ['dispatchForbidden', 'dispatchMalformed', 'dispatchUnsafe', 'dispatchUnavailable'].includes(error?.code)
        ? error.code : 'dispatchUnavailable';
    } finally {
      if (request?.signal === signal) request = undefined;
      busy = false;
      onLock(false);
    }
  }

  async function start() {
    if (!ready || busy || host.signal.aborted) return;
    const currentPrinter = printer;
    const currentReview = review;
    const choices = used.map(({ id }) => ({ id, source: selections[id] }));
    const chosen = { ...options };
    const before = snapshot;
    snapshot = null;
    // A start attempt consumes this review even when the result is uncertain. It can never be resent.
    review = null;
    clearTimeout(expiryTimer);
    expiryTimer = undefined;
    reviewExpired = true;
    clearBed = false;
    selections = {};
    options = defaultOptions();
    const current = ++generation;
    request?.abort();
    request = new AbortController();
    const { signal } = request;
    busy = true;
    onLock(true);
    status = 'dispatchStarting';
    try {
      const result = await startDispatch(host, currentPrinter, currentReview, choices, chosen, before, signal);
      if (signal.aborted || current !== generation) return;
      status = 'dispatchStarted';
      onStarted();
      review = null;
      clearTimeout(expiryTimer);
      expiryTimer = undefined;
      snapshot = null;
      selections = {};
      clearBed = false;
      return result;
    } catch (error) {
      if (signal.aborted || current !== generation) return;
      status = ['dispatchForbidden', 'dispatchMalformed', 'dispatchUnsafe', 'dispatchUncertain'].includes(error?.code)
        ? error.code : 'dispatchUncertain';
    } finally {
      if (request?.signal === signal) request = undefined;
      busy = false;
      onLock(false);
    }
  }

  onMount(() => {
    return () => {
      generation++;
      request?.abort();
      clearTimeout(expiryTimer);
      expiryTimer = undefined;
      onLock(false);
    };
  });

  // A fault can arrive after review or after the initial job receipt. Clearing it must not revive either view.
  $effect(() => {
    if (blocked) revoked = true;
    if (blocked && !busy && (review || revokeReceipt && status === 'dispatchStarted')) {
      snapshot = null;
      untrack(cancel);
    }
  });

  // The reviewed plate's picture lives exactly as long as its unexpired review.
  $effect(() => {
    const blob = review && !reviewExpired ? thumbnailBlob(review.thumbnail_png) : null;
    if (!blob) return;
    const url = URL.createObjectURL(blob);
    thumbnail = url;
    return () => {
      URL.revokeObjectURL(url);
      thumbnail = '';
    };
  });

  let loadedKey = '';
  $effect(() => {
    const key = `${printer?.id ?? ''}|${file?.path ?? ''}|${file?.size ?? ''}`;
    if (key === loadedKey) return;
    loadedKey = key;
    untrack(load);
  });
</script>

{#if eligible || review || status === 'dispatchChecking' || status === 'dispatchReviewing' || status === 'dispatchStarting'
    || status === 'dispatchStarted' || status === 'dispatchMalformed' || status === 'dispatchForbidden'
    || status === 'dispatchExpired' || status === 'dispatchUnsafe' || status === 'dispatchUncertain'}
  <section class="panel dispatch" data-dispatch aria-label={t('dispatchTitle')}>
    <div class="bar">
      <div>
        <h2>{t('dispatchTitle')}</h2>
        {#if !review && !status.startsWith('dispatch')}
          <p>{t(snapshot?.state['/state'] === 'STOPPED' ? 'dispatchStoppedGuidance' : 'dispatchGuidance')}</p>
        {/if}
      </div>
      {#if !review && eligible}
        <button type="button" class="primary" data-dispatch-review disabled={busy} onclick={inspect}>{t('dispatchReview')}</button>
      {/if}
    </div>
    {#if status}
      <p class="dispatch-status" role="status">{t(status)}</p>
    {/if}
    {#if review}
      <div class="dispatch-review" data-dispatch-review-panel>
        <div class="dispatch-summary">
          {#if thumbnail}
            <img data-review-thumbnail src={thumbnail} onerror={() => (thumbnail = '')}
              alt={t('thumbnailReviewAlt', { plate: review.slice.plate, name: basename(review.path) })} />
          {/if}
          <dl>
            <div><dt>{t('dispatchFile')}</dt><dd><bdi>{basename(review.path)}</bdi></dd></div>
            <div><dt>{t('dispatchDigest')}</dt><dd><code>{review.sha256}</code></dd></div>
            <div><dt>{t('dispatchSize')}</dt><dd>{size(review.size)}</dd></div>
            <div><dt>{t('dispatchPrinter')}</dt><dd><bdi>{printer.name || t('unnamed', { number: 1 })}</bdi></dd></div>
            <div><dt>{t('dispatchPlate')}</dt><dd>{review.slice.plate}</dd></div>
            <div><dt>{t('dispatchNozzle')}</dt><dd>{review.slice.nozzle}</dd></div>
          </dl>
        </div>
        <fieldset class="dispatch-settings">
          <legend>{t('dispatchSettings')}</legend>
          <div class="dispatch-options">
            <label>
              <input type="checkbox" data-dispatch-timelapse disabled={busy} checked={options.timelapse}
                onchange={(event) => setOption('timelapse', event.currentTarget.checked)} />
              <span>{t('dispatchTimelapse')}</span>
            </label>
            <label>
              <input type="checkbox" data-dispatch-leveling disabled={busy} checked={options.bed_leveling}
                onchange={(event) => setOption('bed_leveling', event.currentTarget.checked)} />
              <span>{t('dispatchLeveling')}</span>
            </label>
            <label>
              <input type="checkbox" data-dispatch-flow disabled={busy} checked={options.flow_calibration}
                onchange={(event) => setOption('flow_calibration', event.currentTarget.checked)} />
              <span>{t('dispatchFlow')}</span>
            </label>
          </div>
          <dl>
            <div><dt>{t('dispatchBedType')}</dt><dd>{t('dispatchAuto')}</dd></div>
            <div><dt>{t('dispatchVibration')}</dt><dd>{t('dispatchOff')}</dd></div>
            <div><dt>{t('dispatchLayerInspection')}</dt><dd>{t('dispatchOff')}</dd></div>
          </dl>
        </fieldset>
        <p class="dispatch-reminder">{t('dispatchReminder')}</p>
        <div class="dispatch-sources">
          <h3>{t('dispatchSources')}</h3>
          {#each used as filament (filament.id)}
            <label>
              <span>{t('dispatchFilament', { id: filament.id, material: filament.material })}</span>
              <small style={`--filament-color:${filament.color}`}>{filament.color}</small>
              <select data-dispatch-source={filament.id} disabled={busy} value={selections[filament.id] ?? ''}
                onchange={(event) => (selections = { ...selections, [filament.id]: event.currentTarget.value })}>
                <option value="" disabled>{t('dispatchChooseSource')}</option>
                {#each sourceFor(filament) as source}
                  <option value={source.label}>{source.label} · {source.material} · {source.color}</option>
                {/each}
              </select>
            </label>
          {/each}
        </div>
        <label class="dispatch-bed">
          <input type="checkbox" data-dispatch-bed disabled={busy} bind:checked={clearBed} />
          <span>{t('dispatchClearBed')}</span>
        </label>
        <div class="dispatch-actions">
          <button type="button" class="primary" data-dispatch-start disabled={!ready || busy} onclick={start}>{t('dispatchStart')}</button>
          <button type="button" data-dispatch-cancel disabled={busy} onclick={cancel}>{t('uploadCancel')}</button>
        </div>
      </div>
    {/if}
  </section>
{/if}

<style>
  .dispatch { margin-bottom: 1rem; padding: 1rem; border-radius: .8rem; background: var(--card, Canvas); border: var(--line); }
  .bar { display: flex; flex-wrap: wrap; justify-content: space-between; gap: .65rem; align-items: center; }
  button { min-height: 2.5rem; padding: .5rem .95rem; font: inherit; font-weight: 600; border: var(--line); border-radius: .5rem;
    cursor: pointer; background: var(--card, Canvas); color: inherit; }
  button.primary { background: var(--primary-fill, #fa6831); color: var(--primary-foreground, #111); }
  button:disabled { cursor: not-allowed; opacity: .5; }
  input, select { box-sizing: border-box; min-width: 0; max-width: 100%; }
  .dispatch-sources small::before { display: inline-block; content: ''; width: .85rem; height: .85rem;
    vertical-align: middle; border: 1px solid #888; border-radius: 50%; background: var(--filament-color); margin-right: .35rem; }
  .dispatch h2, .dispatch h3, .dispatch p, .dispatch dl { margin: 0; }
  .dispatch h3, .dispatch legend { font-size: .95rem; font-weight: 700; margin-bottom: .5rem; }
  .dispatch-status { color: var(--muted-foreground, inherit); font-size: .875rem; margin-top: .65rem !important; }
  .dispatch-review { margin-top: .8rem; border-top: var(--line, 1px solid #8886); padding-top: .8rem; }
  .dispatch-summary { display: flex; flex-wrap: wrap; align-items: flex-start; gap: 1rem; }
  .dispatch-summary dl { flex: 1 1 14rem; min-width: 0; }
  .dispatch-summary img { flex: none; width: 7.5rem; height: 7.5rem; object-fit: contain; border: var(--line, 1px solid #8886);
    border-radius: .55rem; background: var(--surface, #8881); }
  dl { display: grid; grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr)); gap: .5rem 1rem; }
  dt { color: var(--muted-foreground, inherit); font-size: .8rem; }
  dd { margin: 0; overflow-wrap: anywhere; }
  code { font-size: .8rem; word-break: break-all; }
  .dispatch-settings, .dispatch-reminder, .dispatch-sources { margin-top: 1rem; }
  .dispatch-settings { min-width: 0; border: 0; padding: 0; margin-inline: 0; margin-bottom: 0; }
  .dispatch legend { padding: 0; }
  .dispatch-options { display: flex; flex-wrap: wrap; gap: .25rem 1.25rem; margin-bottom: .5rem; }
  .dispatch-options label { display: flex; align-items: center; gap: .5rem; min-height: 2rem; cursor: pointer; }
  .dispatch-reminder { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .dispatch-sources label { display: grid; grid-template-columns: minmax(8rem, 1fr) auto minmax(8rem, 12rem); align-items: center; gap: .6rem; padding: .35rem 0; }
  .dispatch-sources small { color: var(--muted-foreground, inherit); }
  .dispatch-sources select { min-height: 2.4rem; font: inherit; color: inherit; background: var(--card, Canvas); border: 1px solid var(--input, #888); border-radius: .5rem; padding: .35rem .55rem; }
  .dispatch-bed { display: flex; align-items: center; gap: .5rem; margin-top: 1rem; cursor: pointer; }
  .dispatch-actions { display: flex; flex-wrap: wrap; gap: .65rem; margin-top: 1rem; }
  @container (width < 32rem) { .dispatch-sources label { grid-template-columns: 1fr; } .dispatch-sources select { width: 100%; } }
</style>
