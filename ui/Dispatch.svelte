<script>
  import { onMount, tick, untrack } from 'svelte';
  import { dispatchAlert, occupied as atWork, readDispatchSnapshot, reviewDispatch, slicedPlate, startDispatch,
    thumbnailBlob } from './dispatch.js';

  let { host, printer, file, name = '', preview = undefined, blocked = false, occupied = false, revokeReceipt = true,
    onReview = () => {}, onView = () => {}, onLock = () => {}, onStarted = () => {} } = $props();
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
  // Seen busy or alerting since eligibility was read, so that read may no longer hold.
  let changed = $state(false);
  let section;
  let reviewHeading = $state();
  let reviewButton = $state();
  let expiryTimer;
  let generation = 0;
  let request;
  // Set by any block or job since the review began, so one that clears mid-request cannot revive it.
  let revoked = false;

  const eligible = $derived(!blocked && !occupied && snapshot?.eligible === true);
  const ready = $derived(!blocked && !occupied && review && !reviewExpired && clearBed
    && used.every(filament => selections[filament.id])
    && new Set(used.map(filament => selections[filament.id])).size === used.length);
  const used = $derived(review?.slice?.filaments ?? []);
  const plate = $derived(slicedPlate(review));
  const sourceFor = filament => (review?.sources ?? []).filter(source => source.material === filament.material
    && (used.length === 1 || source.label !== 'external'));
  // From the first review request to the start's answer, only a picture of the reviewed bytes may be shown.
  const covering = $derived(!!review || status === 'dispatchReviewing' || status === 'dispatchStarting');
  const shown = $derived(eligible || !!review || ['dispatchChecking', 'dispatchReviewing', 'dispatchStarting',
    'dispatchStarted', 'dispatchMalformed', 'dispatchForbidden', 'dispatchExpired', 'dispatchUnsafe',
    'dispatchUncertain'].includes(status));
  // Never claim readiness from an old read. A new one takes the person's refresh.
  const outdated = $derived(changed && !blocked && !occupied && !busy && !review && !eligible
    && status !== 'dispatchChecking' && status !== 'dispatchUncertain');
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

  // Keep the keyboard with the review as its buttons come and go, but never take it from elsewhere.
  async function keepFocus(target) {
    await tick();
    const root = section?.getRootNode();
    const active = root?.activeElement;
    if (!active || active === root.body || section.contains(active)) target()?.focus({ preventScroll: true });
  }

  function cancelReview() {
    cancel();
    keepFocus(() => reviewButton);
  }

  // Leaving the file drops an outstanding review. Outcomes of a request or a start stay readable.
  export function revoke() {
    if (review) cancel();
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
    changed = occupied || blocked;
    try {
      const result = await readDispatchSnapshot(host, currentPrinter, signal);
      if (signal.aborted || current !== generation) return;
      snapshot = result;
      if (!result.eligible && (atWork(result.device) || dispatchAlert(result.device))) changed = true;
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
    // Before any wait: a preview still in flight must not change the page during this review or its start.
    onReview();
    status = 'dispatchReviewing';
    try {
      const fresh = await readDispatchSnapshot(host, currentPrinter, signal);
      if (!fresh.eligible) throw Object.assign(new Error(), { code: 'dispatchUnsafe' });
      const result = await reviewDispatch(host, currentPrinter, currentFile, fresh, signal);
      if (signal.aborted || current !== generation) return;
      if (revoked || blocked || occupied) throw Object.assign(new Error(), { code: 'dispatchUnsafe' });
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
      keepFocus(() => reviewHeading);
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
      onView({ status: '', reviewing: false });
    };
  });

  $effect(() => {
    const view = { status, reviewing: !!review || status === 'dispatchReviewing' };
    untrack(() => onView(view));
  });

  // A fault can arrive after review or after the initial job receipt. Clearing it must not revive either view.
  $effect(() => {
    if (blocked) revoked = true;
    if (blocked && !busy && (review || revokeReceipt && status === 'dispatchStarted')) {
      snapshot = null;
      untrack(cancel);
    }
  });

  $effect(() => {
    if (blocked || occupied) changed = true;
  });

  // A job begun elsewhere ends an outstanding review. A start's own receipt or uncertainty stays.
  $effect(() => {
    if (!occupied) return;
    revoked = true;
    if (!busy && review) untrack(cancel);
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

<section class="dispatch" bind:this={section} data-dispatch={shown ? '' : undefined}
  aria-label={shown ? t('dispatchTitle') : undefined}>
  {#if covering}
    <div class="preview reviewed" aria-live="polite">
      {#if review && thumbnail}
        <img data-review-thumbnail src={thumbnail} onerror={() => (thumbnail = '')}
          alt={t('thumbnailReviewAlt', { plate: review.slice.plate, name: basename(review.path) })} />
        <span class="stamp">{t('reviewStamp')}</span>
      {:else if review && !reviewExpired}
        <p>{t('thumbnailNone')}</p>
      {:else}
        <!-- The status below says what is happening; no cached picture stands in meanwhile. -->
        <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 2 3 7v10l9 5 9-5V7ZM3 7l9 5 9-5M12 12v10" /></svg>
      {/if}
    </div>
  {:else}
    {@render preview?.()}
  {/if}
  {#if shown}
    {#if !review && eligible}
      <div class="dispatch-start">
        <button type="button" class="primary" data-dispatch-review bind:this={reviewButton} disabled={busy}
          onclick={inspect}>
          {t('dispatchReview')}</button>
        {#if !status.startsWith('dispatch')}
          <p>{t(snapshot?.state['/state'] === 'STOPPED' ? 'dispatchStoppedGuidance' : 'dispatchGuidance')}</p>
        {/if}
      </div>
    {/if}
    {#if status}
      <p class="dispatch-status" role="status">{t(status)}</p>
    {/if}
    {#if review}
      <div class="dispatch-review" data-dispatch-review-panel>
        <h3 tabindex="-1" bind:this={reviewHeading}>{t('dispatchTitle')}</h3>
        <dl class="dispatch-summary">
          <div><dt>{t('dispatchFile')}</dt><dd><bdi>{basename(review.path)}</bdi></dd></div>
          <div><dt>{t('dispatchSize')}</dt><dd>{size(review.size)}</dd></div>
          <div><dt>{t('dispatchPrinter')}</dt>
            <dd><bdi>{name || printer.name || t('unnamed', { number: 1 })}</bdi></dd></div>
          <div><dt>{t('dispatchPlate')}</dt><dd>{review.slice.plate}</dd></div>
          <div><dt>{t('dispatchNozzle')}</dt><dd>{review.slice.nozzle}</dd></div>
        </dl>
        <details class="dispatch-digest">
          <summary>{t('dispatchVerification')}</summary>
          <dl>
            <div><dt>{t('dispatchDigest')}</dt><dd><code>{review.sha256}</code></dd></div>
          </dl>
        </details>
        <div class="dispatch-sources">
          <h3>{t('dispatchSources')}</h3>
          {#each used as filament (filament.id)}
            <label>
              <span>{t('dispatchFilament', { id: filament.id, material: filament.material })}</span>
              <small style={`--filament-color:${filament.color}`}>{filament.color}</small>
              <select data-dispatch-source={filament.id} disabled={busy} value={selections[filament.id] ?? ''}
                onchange={(event) => {
                  selections = { ...selections, [filament.id]: event.currentTarget.value };
                  // The plate confirmation applies to what was shown when it was ticked.
                  clearBed = false;
                }}>
                <option value="" disabled>{t('dispatchChooseSource')}</option>
                {#each sourceFor(filament) as source}
                  <option value={source.label}>{source.label} · {source.material} · {source.color}</option>
                {/each}
              </select>
            </label>
          {/each}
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
            <div data-sliced-plate><dt>{t('dispatchSlicedPlate')}</dt>
              <dd>{t(plate ? `bedType_${plate}` : 'bedTypeUnknown')}</dd></div>
            <div><dt>{t('dispatchBedType')}</dt><dd>{t('dispatchAuto')}</dd></div>
            <div><dt>{t('dispatchVibration')}</dt><dd>{t('dispatchOff')}</dd></div>
            <div><dt>{t('dispatchLayerInspection')}</dt><dd>{t('dispatchOff')}</dd></div>
          </dl>
          <p class="dispatch-requests">{t('dispatchRequestNote')}</p>
        </fieldset>
        <p class="dispatch-reminder">{t('dispatchReminder')}</p>
        <label class="dispatch-bed">
          <input type="checkbox" data-dispatch-bed disabled={busy} bind:checked={clearBed} />
          <span>{t('dispatchClearBed')}</span>
        </label>
        <div class="dispatch-actions">
          <button type="button" class="primary" data-dispatch-start disabled={!ready || busy} onclick={start}>
            {t('dispatchStart')}</button>
          <button type="button" data-dispatch-cancel disabled={busy} onclick={cancelReview}>{t('uploadCancel')}</button>
        </div>
      </div>
    {/if}
  {/if}
  {#if outdated}
    <p class="dispatch-status" data-dispatch-stale role="status">{t('dispatchStale')}</p>
  {/if}
</section>

<style>
  .dispatch { min-width: 0; }
  .dispatch h3, .dispatch p, .dispatch dl { margin: 0; }
  button { box-sizing: border-box; min-height: 2.65rem; max-width: 100%; padding: .5rem 1.1rem; font: inherit;
    font-weight: 600; border: 1px solid var(--input, #888); border-radius: .5rem; cursor: pointer;
    background: var(--card, Canvas); color: inherit; }
  button.primary { background: var(--primary-fill, #fa6831); color: var(--primary-foreground, #111);
    border-color: transparent; }
  button.primary:enabled:hover { background: var(--primary-hovered, #ff7b4a); }
  button:disabled { cursor: default; opacity: .5; }
  :is(button, select, input, summary):focus-visible { outline: 2px solid var(--ring, #4e81f8); outline-offset: 2px; }
  input, select { box-sizing: border-box; min-width: 0; max-width: 100%; }
  .preview { position: relative; display: grid; grid-template-columns: minmax(0, 1fr); justify-items: center;
    align-content: center; text-align: center; gap: .75rem; min-height: 12rem; margin-top: .8rem; padding: 1rem;
    box-sizing: border-box; background: var(--surface, #8881); border: 1px solid var(--border, #8886);
    border-radius: .6rem; }
  .preview p { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .preview svg { width: 2.5rem; height: 2.5rem; fill: none; stroke: var(--muted-foreground, currentColor);
    stroke-width: 1.5; stroke-linejoin: round; }
  .preview img { width: min(100%, 12rem); aspect-ratio: 1; object-fit: contain; }
  .stamp { justify-self: start; padding: .15rem .45rem; border-radius: .35rem; font-size: .75rem;
    background: var(--card, Canvas); color: var(--success-text, inherit); }
  .dispatch-start { display: flex; flex-direction: column; gap: .5rem; margin-top: .8rem; }
  .dispatch-start p, .dispatch-status { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .dispatch-status { margin-top: .65rem !important; }
  .dispatch-review { margin-top: .8rem; }
  .dispatch h3, .dispatch legend { font-size: .95rem; font-weight: 700; margin-bottom: .5rem; }
  dl { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(9rem, 100%), 1fr)); gap: .5rem 1rem; }
  dt { color: var(--muted-foreground, inherit); font-size: .8rem; }
  dd { margin: 0; overflow-wrap: anywhere; }
  code { font-size: .8rem; word-break: break-all; }
  .dispatch-digest { margin-top: .65rem; font-size: .875rem; }
  .dispatch-digest summary { cursor: pointer; color: var(--muted-foreground, inherit); }
  .dispatch-digest dl { margin-top: .4rem; }
  .dispatch-settings, .dispatch-sources, .dispatch-reminder, .dispatch-bed { margin-top: .9rem; }
  .dispatch-sources, .dispatch-settings { border-top: 1px solid var(--border, #8886); padding-top: .9rem; }
  .dispatch-settings { min-width: 0; border-width: 1px 0 0; margin-inline: 0; margin-bottom: 0; padding-inline: 0;
    padding-bottom: 0; }
  .dispatch legend { float: left; width: 100%; padding: 0; }
  .dispatch legend + * { clear: both; }
  .dispatch-options { display: flex; flex-wrap: wrap; gap: .25rem 1.25rem; margin-bottom: .5rem; }
  .dispatch-options label { display: flex; align-items: center; gap: .5rem; min-height: 2rem; cursor: pointer; }
  .dispatch-reminder, .dispatch-requests { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .dispatch-requests { margin-top: .65rem !important; }
  .dispatch-sources label { display: flex; flex-wrap: wrap; align-items: center; gap: .6rem; padding: .35rem 0; }
  .dispatch-sources small { color: var(--muted-foreground, inherit); }
  .dispatch-sources small::before { display: inline-block; content: ''; width: .85rem; height: .85rem;
    vertical-align: middle; border: 1px solid #888; border-radius: 50%; background: var(--filament-color);
    margin-right: .35rem; }
  .dispatch-sources select { flex: 1 1 10rem; min-height: 2.65rem; font: inherit; color: inherit;
    background: var(--card, Canvas); border: 1px solid var(--input, #888); border-radius: .5rem;
    padding: .35rem .55rem; }
  .dispatch-bed { display: flex; align-items: center; gap: .6rem; cursor: pointer; font-weight: 600;
    padding-top: .9rem; border-top: 1px solid var(--border, #8886); }
  .dispatch-bed input { flex: none; width: 1.05rem; height: 1.05rem; }
  .dispatch-actions { display: flex; flex-wrap: wrap; gap: .65rem; margin-top: 1rem; }
  .dispatch-actions .primary { flex: 1 1 10rem; }
</style>
