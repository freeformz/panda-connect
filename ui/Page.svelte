<script>
  import { onMount, untrack } from 'svelte';
  import { cameraEnabled, cameraSupport, playCamera } from './camera.js';
  import { compareSlices, inspect, listPrinters, loadPreview } from './reader.js';
  import { controlAlert, readControls, sendControl } from './controls.js';
  import { uploadSlice, validFile } from './upload.js';
  import { alertKey, currentDevices, dispatchAlert, hmsReport, jobThumbnails, revokesReceipt, watchDevice }
    from './dispatch.js';
  import Dispatch from './dispatch-view.js';

  let { host } = $props();
  const id = $props.id();
  const t = (key, params) => host.t(key, params);
  const errors = ['forbidden', 'disabled', 'offline', 'noCard', 'unsupported', 'unavailable', 'timeout', 'changed',
    'listingTooLarge'];
  const uploadErrors = ['uploadInvalid', 'uploadCollision', 'uploadUnavailable', 'uploadForbidden', 'uploadFailed',
    'uploadCancelled', 'uploadUncertain'];
  const limit = 16 * 1024 * 1024;

  // Preserve the user's choice and anonymous labels across empty, failed or reordered discoveries.
  const numbers = new Map();
  let preferredId;
  let printers = $state.raw([]);
  let printer = $state.raw(null);
  let files = $state.raw([]);
  let selected = $state.raw(null);
  let query = $state('');
  let sort = $state('dateDesc');
  let status = $state('');
  const refreshing = $derived(status === 'loadingPrinters' || status === 'loadingFiles');
  let previewStatus = $state('');
  let image = $state('');
  let request;
  let uploadInspection = $state.raw(null);
  let uploadFile = $state.raw(null);
  let uploadStatus = $state('');
  let uploadPhase = $state('');
  let uploadSent = $state(0);
  let uploadTotal = $state(0);
  let uploadRequest;
  let uploadCancelling = $state(false);
  let uploadDragging = $state(false);
  let uploadGeneration = 0;
  const uploading = $derived(uploadStatus === 'uploading' || uploadStatus === 'uploadVerifying' || uploadCancelling);

  // The camera has its own requests and state: it needs neither storage access nor a card.
  let camera = $state(false);
  let cameraStatus = $state('');
  let playing = $state(false);
  let live = $state(false);
  let screen = $state.raw(null);
  let metadata;
  let playback;
  const unplayable = ['cameraTrust', 'cameraUnsupported', 'cameraInsecure'];

  let controlsSnapshot = $state.raw(null);
  let controlsStatus = $state('');
  let controlRequest;
  let controlActionRequest;
  let controlAction = $state('');
  let controlStopConfirmation = $state('');
  let controlGeneration = 0;
  let controlBusy = $state(false);
  let dispatchBusy = $state(false);
  const canChooseUpload = $derived(uploadInspection?.writable && printer && !uploading && !controlBusy && !dispatchBusy
    && !refreshing && !controlAction && uploadStatus !== 'uploadConfirm');
  // The latest fresh read of a device, and the fleet row it was read against.
  let seen = $state.raw(null);
  let reads = 0;
  let root;
  // The picture of the current or last print, and the fleet row's job beside the read that last confirmed it.
  let jobImage = $state.raw(null);
  let jobFleet = $state.raw(null);
  let thumbnails;
  // Whether the alert behind the controls status was the lone lens notice.
  let controlsLens = $state(false);

  function fleetRow() {
    const live = printer && host.fleet?.device?.(printer.id);
    return live?.connected && live.id === printer.id && live.state ? live : null;
  }

  function fleetJob() {
    const live = printer && host.fleet?.device?.(printer.id);
    return live ? JSON.stringify([live.connected, live.retired, live.state?.['/job/id'], live.job?.id, live.job?.running,
      live.state?.['/bambu/dispatch_enabled']]) : null;
  }

  // Taken before a read starts, so a fleet change during the read still applies.
  function mark() {
    return untrack(() => ({ order: ++reads, fleetKey: alertKey(fleetRow()), jobKey: fleetJob() }));
  }

  function observe(device, { order, fleetKey, jobKey }) {
    const last = untrack(() => seen);
    if (device?.connected === true && device.state && !(last?.order > order)) {
      seen = { device, order, fleetKey };
      jobFleet = jobKey;
      thumbnails?.observe(device);
    }
  }

  function showJobThumbnail(value) {
    untrack(() => {
      if (jobImage) URL.revokeObjectURL(jobImage.url);
      jobImage = value && { url: URL.createObjectURL(value.blob), current: value.current };
    });
  }

  const shownJobImage = $derived(jobImage && fleetJob() === jobFleet ? jobImage : null);

  // The host's fleet and fresh reads can revoke a stale view, never authorize a command.
  const current = $derived.by(() => currentDevices(seen?.device.id === printer?.id ? seen : null, fleetRow()));
  const fleetAlert = $derived(current.map((device) => controlAlert(device.state)).find(Boolean) ?? null);
  const dispatchBlocked = $derived(current.some((device) => !!dispatchAlert(device)));
  const revokeReceipt = $derived(current.some((device) => revokesReceipt(device, device !== seen?.device)));
  const hmsReports = $derived(current.map(hmsReport));

  $effect(() => {
    const device = printer;
    if (!device) return;
    return untrack(() => {
      const watched = jobThumbnails(host, device, showJobThumbnail);
      thumbnails = watched;
      const stop = watchDevice(host, device, {
        visible: () => !document.hidden && (root?.checkVisibility?.() ?? true), before: mark, onDevice: observe,
        onStale: watched.clear,
      });
      return () => {
        stop();
        watched.clear();
        if (thumbnails === watched) thumbnails = undefined;
      };
    });
  });
  // Anything beyond the lone lens notice lists every reported code, the lens included.
  const hmsBlocking = $derived(hmsReports.some((report) => !report.lensOnly
    && (report.issues.length || report.unreadable)));
  const hmsIssues = $derived(hmsBlocking
    ? [...new Map(hmsReports.flatMap((report) => report.issues).map((issue) => [issue.code, issue])).values()] : []);
  const hmsUnreadable = $derived(hmsReports.some((report) => report.unreadable));
  const hmsLensNotice = $derived(!hmsBlocking && hmsReports.some((report) => report.lensOnly));
  const hmsLensRestricted = $derived(hmsLensNotice && hmsReports.some((report) => report.restricted));
  // The lone lens notice has its own warning instead of the generic alert.
  const shownFleetAlert = $derived(current.filter((device) => !hmsReport(device).lensOnly)
    .map((device) => controlAlert(device.state)).find(Boolean) ?? null);
  const shownControlsStatus = $derived.by(() => {
    if (controlsStatus === 'loadingControls') return '';
    if (controlsStatus === 'controlsUncertain') return controlsStatus;
    if (shownFleetAlert || controlsStatus === 'controlsAlert' && controlsLens) return '';
    // Never claim there is no active alert while the fleet reports one.
    return fleetAlert && controlsStatus === 'controlsStopped' ? '' : controlsStatus;
  });
  const controlsReady = $derived(!fleetAlert && controlsSnapshot?.phase === 'ready');
  $effect(() => {
    if (fleetAlert && !controlBusy && controlsSnapshot?.phase === 'ready') {
      controlsSnapshot = null;
      controlsStatus = fleetAlert;
      controlsLens = !shownFleetAlert;
      cancelControl();
    }
  });
  const controlsActionReady = $derived(controlsReady && !controlBusy && !dispatchBusy && !uploading && !refreshing);
  const knownControlErrors = ['controlsTimeout', 'controlsUnavailable', 'controlsDisabled'];

  const visible = $derived.by(() => {
    const text = query.trim().normalize().toLowerCase();
    return files.filter((file) => file.name.normalize().toLowerCase().includes(text))
      .sort((a, b) => compareSlices(a, b, sort));
  });

  function size(bytes) {
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
    let unit = 0;
    while (bytes >= 1024 && unit < units.length - 1) {
      bytes /= 1024;
      unit++;
    }
    return t('fileSize', { number: Math.round(bytes * 100) / 100, unit: units[unit] });
  }

  function label(device) {
    const name = device.name?.trim();
    if (name && name !== device.id) return name;
    return numbers.size === 1 ? 'X1 Carbon' : t('unnamed', { number: numbers.get(device.id) });
  }

  // A preview depends on its selection, and the selection on a fresh listing. Only one read can be current.
  function select(file) {
    request?.abort();
    if (image) URL.revokeObjectURL(image);
    image = '';
    selected = file;
    previewStatus = file?.size > limit ? 'tooLarge' : '';
  }

  function clearUpload() {
    uploadGeneration++;
    uploadDragging = false;
    uploadRequest?.abort();
    uploadRequest = undefined;
    uploadCancelling = false;
    uploadInspection = null;
    uploadFile = null;
    uploadStatus = '';
    uploadPhase = '';
    uploadSent = 0;
    uploadTotal = 0;
  }

  function reset(message, preserveUpload = false) {
    select(null);
    files = [];
    query = '';
    status = message;
    if (preserveUpload) uploadInspection = null;
    else clearUpload();
  }

  function stopUpload() {
    if (!uploadRequest || uploadCancelling) return;
    uploadCancelling = true;
    uploadRequest.abort();
  }

  function chooseUploadFile(files) {
    if (!canChooseUpload || host.signal.aborted) return;
    const file = files?.[0];
    uploadFile = null;
    uploadPhase = '';
    uploadSent = 0;
    uploadTotal = 0;
    if (files?.length !== 1) {
      uploadStatus = 'uploadSingle';
      return;
    }
    if (!validFile(file)) {
      uploadStatus = 'uploadInvalid';
      return;
    }
    uploadFile = file;
    uploadStatus = 'uploadConfirm';
    uploadTotal = file.size;
  }

  function chooseUpload(event) {
    const input = event.currentTarget;
    if (input.files?.length) chooseUploadFile(input.files);
    input.value = '';
  }

  function dragUpload(event) {
    event.preventDefault();
    event.stopPropagation();
    if (event.type === 'dragleave' || event.type === 'drop') {
      uploadDragging = false;
      if (event.type === 'drop' && event.dataTransfer?.types.includes('Files')) chooseUploadFile(event.dataTransfer.files);
      return;
    }
    const transfer = event.dataTransfer;
    if (!transfer) return;
    uploadDragging = canChooseUpload && transfer.types.includes('Files');
    transfer.dropEffect = uploadDragging ? 'copy' : 'none';
  }

  async function upload() {
    if (!uploadFile || !printer || !uploadInspection?.writable || uploading || controlBusy || dispatchBusy || refreshing || controlAction
        || host.signal.aborted) return;
    if (previewStatus === 'loadingPreview') select(selected);
    request = undefined;
    const generation = ++uploadGeneration;
    const uploadName = uploadFile.name;
    const uploadSize = uploadFile.size;
    uploadRequest = new AbortController();
    const { signal } = uploadRequest;
    uploadCancelling = false;
    uploadStatus = 'uploading';
    uploadPhase = 'checking';
    uploadSent = 0;
    uploadTotal = uploadFile.size;
    try {
      await uploadSlice(host, printer, uploadFile, signal, ({ phase, sent, total }) => {
        if (signal.aborted || uploadGeneration !== generation || uploadRequest?.signal !== signal) return;
        uploadPhase = phase;
        uploadSent = sent;
        uploadTotal = total;
      }, inspect);
      if (signal.aborted || uploadGeneration !== generation || uploadRequest?.signal !== signal) {
        if (uploadGeneration === generation) {
          uploadRequest = undefined;
          uploadCancelling = false;
          uploadStatus = 'uploadUncertain';
        }
        return;
      }
      uploadRequest = undefined;
      uploadCancelling = false;
      uploadStatus = 'uploadVerifying';
      const currentPrinter = printer;
      const refreshed = await refresh(currentPrinter, true);
      if (uploadGeneration !== generation) return;
      const expectedPath = `sdcard/${uploadName}`;
      const found = refreshed?.ok && refreshed.files?.find(file => file.printerId === currentPrinter.id
        && file.name === uploadName && file.path === expectedPath && file.size === uploadSize);
      if (!found) {
        uploadStatus = 'uploadUncertain';
        return;
      }
      uploadFile = null;
      uploadStatus = 'uploadComplete';
    } catch (error) {
      if (uploadGeneration !== generation || uploadRequest?.signal !== signal) return;
      if (error?.code === 'uploadUncertain') uploadStatus = error.code;
      else if (signal.aborted) uploadStatus = 'uploadCancelled';
      else uploadStatus = uploadErrors.includes(error?.code) ? error.code : 'uploadUnavailable';
    } finally {
      if (uploadGeneration === generation && uploadRequest?.signal === signal) {
        uploadRequest = undefined;
        uploadCancelling = false;
      }
    }
  }

  function stopCamera() {
    playback?.abort();
    playback = undefined;
    playing = false;
    live = false;
    cameraStatus = '';
  }

  function hideCamera() {
    stopCamera();
    metadata?.abort();
    camera = false;
  }

  async function findCamera({ id }) {
    metadata = new AbortController();
    const { signal } = metadata;
    try {
      const enabled = await cameraEnabled(host, id, signal);
      if (signal.aborted) return;
      camera = enabled;
      if (enabled) cameraStatus = cameraSupport();
    } catch {
      // No camera control without a clear yes.
    }
  }

  // Only an explicit click reaches the camera. Nothing restarts it.
  async function play() {
    if (playing || !printer || !screen || document.hidden || host.signal.aborted) return;
    stopCamera();
    playback = new AbortController();
    const { signal } = playback;
    playing = true;
    cameraStatus = 'loadingCamera';
    try {
      await playCamera(host, printer.id, screen, signal, (shown) => {
        if (signal.aborted) return;
        live = shown;
        cameraStatus = shown ? '' : 'loadingCamera';
      });
    } catch (error) {
      if (signal.aborted) return;
      stopCamera();
      if (error?.name !== 'AbortError') cameraStatus = error?.code ?? 'cameraFailed';
    }
  }

  function clearControls() {
    controlGeneration++;
    controlRequest?.abort();
    controlActionRequest?.abort();
    controlRequest = undefined;
    controlActionRequest = undefined;
    controlsSnapshot = null;
    controlsStatus = '';
    controlAction = '';
    controlStopConfirmation = '';
    controlBusy = false;
    controlsLens = false;
  }

  async function loadControls(device) {
    clearControls();
    if (!device || host.signal.aborted) return;
    const generation = controlGeneration;
    controlRequest = new AbortController();
    const { signal } = controlRequest;
    controlsStatus = 'loadingControls';
    try {
      const before = mark();
      const snapshot = await readControls(host, device, signal);
      if (signal.aborted || controlGeneration !== generation || controlRequest?.signal !== signal) return;
      controlRequest = undefined;
      controlsSnapshot = snapshot;
      observe(snapshot.device, before);
      controlsLens = hmsReport(snapshot.device).lensOnly;
      controlsStatus = snapshot.alert ?? (snapshot.phase === 'idle' ? 'controlsIdle'
        : snapshot.phase === 'stopped' ? 'controlsStopped'
        : snapshot.phase === 'ready' ? ''
        : ['unsafe', 'noRights', 'notReady'].includes(snapshot.phase) ? 'controlsNotReady'
        : snapshot.phase === 'disabled' ? 'controlsDisabled' : 'controlsUnavailable');
    } catch (error) {
      if (signal.aborted || controlGeneration !== generation || controlRequest?.signal !== signal) return;
      controlRequest = undefined;
      controlsSnapshot = null;
      controlsStatus = knownControlErrors.includes(error?.code) ? error.code : 'controlsUnavailable';
    }
  }

  function chooseControl(action) {
    if (!controlsActionReady || dispatchBusy || !controlsSnapshot.available?.[action] || host.signal.aborted) return;
    controlAction = action;
    controlStopConfirmation = '';
  }

  function cancelControl() {
    if (controlBusy) return;
    controlAction = '';
    controlStopConfirmation = '';
  }

  async function confirmControl() {
    if (!controlsActionReady || dispatchBusy || !controlAction || host.signal.aborted) return;
    if (controlAction === 'stop' && controlStopConfirmation !== 'stop') return;
    const displayed = controlsSnapshot;
    const generation = controlGeneration;
    let commandAttempted = false;
    controlBusy = true;
    controlActionRequest = new AbortController();
    const { signal } = controlActionRequest;
    try {
      // The confirmation is tied to this snapshot, but the command always uses one fresh GET immediately before it.
      const before = mark();
      const fresh = await readControls(host, printer, signal);
      if (!signal.aborted) observe(fresh.device, before);
      if (fresh.alert || fleetAlert) {
        controlsSnapshot = null;
        controlsStatus = fresh.alert ?? fleetAlert;
        controlsLens = fresh.alert ? hmsReport(fresh.device).lensOnly : !shownFleetAlert;
        controlAction = '';
        controlStopConfirmation = '';
        return;
      }
      const sameJob = fresh.phase === 'ready' && displayed.device.id === fresh.device.id
        && displayed.device.capability_epoch === fresh.device.capability_epoch
        && displayed.jobId === fresh.jobId && displayed.token === fresh.token
        && displayed.state['/state'] === fresh.state['/state']
        && displayed.state['/bambu/gcode_state'] === fresh.state['/bambu/gcode_state']
        && displayed.current?.id === fresh.current?.id
        && displayed.current?.state === fresh.current?.state;
      if (!sameJob || !fresh.available?.[controlAction]) {
        throw Object.assign(new Error('controlsChanged'), { code: 'controlsChanged' });
      }
      commandAttempted = true;
      await sendControl(host, fresh, controlAction, signal);
      if (signal.aborted || controlGeneration !== generation) return;
      controlsSnapshot = null;
      controlsStatus = 'controlSent';
      controlAction = '';
      controlStopConfirmation = '';
    } catch (error) {
      if (!signal.aborted && !host.signal.aborted && controlGeneration === generation) {
        controlsSnapshot = null;
        if (!commandAttempted) {
          controlsStatus = error?.code === 'controlsChanged' ? 'controlsChanged'
            : knownControlErrors.includes(error?.code) ? error.code : 'controlsUnavailable';
        } else {
          controlsStatus = error?.code === 'controlsRefused' ? 'controlsRefused' : 'controlsUncertain';
        }
        controlAction = '';
        controlStopConfirmation = '';
      }
    } finally {
      if (controlActionRequest?.signal === signal) {
        controlActionRequest = undefined;
        controlBusy = false;
      }
    }
  }

  async function refresh(device, preserveUpload = false) {
    if (host.signal.aborted || controlBusy || dispatchBusy || (!device && refreshing) || (uploading && !preserveUpload)) return;
    clearControls();
    // Every refresh, Retry included, stops the camera on purpose: the printer is revalidated before another Play.
    hideCamera();
    reset(device ? 'loadingFiles' : 'loadingPrinters', preserveUpload);
    printer = device;
    request = new AbortController();
    const { signal } = request;
    try {
      if (!device) {
        printers = [];
        const result = await listPrinters(host, signal);
        if (signal.aborted || request?.signal !== signal) return;
        for (const { id } of result) {
          if (!numbers.has(id)) numbers.set(id, numbers.size + 1);
        }
        printers = result;
        printer = preferredId ? result.find((item) => item.id === preferredId)
          : result.find((item) => item.connected) ?? result[0];
      }
      if (!printer) {
        status = printers.length ? 'missingPrinter' : 'noPrinters';
        return;
      }
      preferredId = printer.id;
      loadControls(printer);
      findCamera(printer);
      status = 'loadingFiles';
      const result = await inspect(host, printer, signal);
      if (signal.aborted || request?.signal !== signal) return;
      request = undefined;
      uploadInspection = result;
      files = result.files;
      status = files.length ? '' : 'empty';
      select(visible[0]);
      return { ok: true, files: result.files };
    } catch (error) {
      if (!signal.aborted && request?.signal === signal) {
        request = undefined;
        reset(errors.includes(error?.code) ? error.code : 'unavailable', preserveUpload);
      }
      return { ok: false };
    }
  }

  async function preview() {
    if (!selected || previewStatus || image || uploading || host.signal.aborted) return;
    request = new AbortController();
    const { signal } = request;
    previewStatus = 'loadingPreview';
    try {
      const blob = await loadPreview(host, printer, selected, signal);
      if (signal.aborted || request?.signal !== signal) return;
      request = undefined;
      image = URL.createObjectURL(blob);
      previewStatus = '';
    } catch (error) {
      if (signal.aborted || request?.signal !== signal) return;
      request = undefined;
      if (error?.code === 'noPreview' || error?.code === 'tooLarge') previewStatus = error.code;
      else reset(errors.includes(error?.code) ? error.code : 'unavailable');
    }
  }

  function search(event) {
    query = event.currentTarget.value;
    if (!visible.includes(selected)) select(visible[0]);
  }

  onMount(() => {
    function dispose() {
      hideCamera();
      clearControls();
      reset('');
      printer = null;
      printers = [];
      preferredId = undefined;
      numbers.clear();
    }
    if (host.signal.aborted) return dispose();
    host.signal.addEventListener('abort', dispose, { once: true });
    refresh();
    return () => {
      host.signal.removeEventListener('abort', dispose);
      dispose();
    };
  });
</script>

<div class="browser" bind:this={root}>
  <header>
    <div class="title">
      <svg viewBox="0 0 24 24" aria-hidden="true">
        <path d="M5 21V9l6-7h7a1 1 0 0 1 1 1v18a1 1 0 0 1-1 1H6a1 1 0 0 1-1-1Z M10 7v2m3-4v4m3-4v4" />
      </svg>
      <h1>{t('title')}</h1>
      <span class="badge">{t(uploadInspection?.writable ? 'browser' : 'readOnly')}</span>
    </div>
    <div class="controls">
      {#if printers.length > 1 || (printers.length && !printer)}
        <select aria-label={t('printer')} disabled={uploading || controlBusy || dispatchBusy} onchange={(event) => refresh(printers[event.currentTarget.value])}>
          {#if !printer}
            <option value="" disabled selected>{t('choosePrinter')}</option>
          {/if}
          {#each printers as device, i}
            <option value={i} selected={device === printer}>{label(device)}</option>
          {/each}
        </select>
      {:else if printer}
        <bdi>{label(printer)}</bdi>
      {/if}
      <button type="button" disabled={refreshing || uploading || controlBusy || dispatchBusy} onclick={() => refresh()}>
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <path d="M21 4v6h-6m6 0a9 9 0 1 0-2 8" />
        </svg>
        {t('refresh')}
      </button>
    </div>
  </header>

  {#if hmsLensNotice}
    <section class="panel hms lens" data-hms-lens role="status">
      <h2>{t('hmsLensTitle')}</h2>
      <p><code>{hmsReports.find((report) => report.lensOnly).issues[0].code}</code> {t('hmsLens')}</p>
      {#if hmsLensRestricted}
        <p>{t('hmsLensControls')}</p>
      {/if}
    </section>
  {:else if hmsBlocking}
    <section class="panel hms blocking" data-hms-blocking role="alert">
      <h2>{t('hmsTitle')}</h2>
      <p>{t('hmsGuidance')}</p>
      <ul>
        {#each hmsIssues as issue (issue.code)}
          <li><code>{issue.code}</code> {t(issue.advice)}</li>
        {/each}
        {#if hmsUnreadable}
          <li>{t('hmsUnreadable')}</li>
        {/if}
      </ul>
    </section>
  {/if}

  {#if shownFleetAlert || controlsReady || shownControlsStatus}
    <section class="panel controls-panel" aria-label={t('printControlsTitle')}>
      <div class="bar">
        <div>
          <h2>{t('printControlsTitle')}</h2>
          {#if controlsReady}<p>{t('printControlsGuidance')}</p>{/if}
        </div>
        {#if controlsReady}
          <div class="control-actions" aria-label={t('printControlsActions')}>
            {#if controlsSnapshot.available.pause}
              <button type="button" data-action="pause" disabled={controlBusy || dispatchBusy || uploading || refreshing} onclick={() => chooseControl('pause')}>{t('pausePrint')}</button>
            {/if}
            {#if controlsSnapshot.available.resume}
              <button type="button" data-action="resume" disabled={controlBusy || dispatchBusy || uploading || refreshing} onclick={() => chooseControl('resume')}>{t('resumePrint')}</button>
            {/if}
            {#if controlsSnapshot.available.stop}
              <button type="button" class="danger" data-action="stop" disabled={controlBusy || dispatchBusy || uploading || refreshing} onclick={() => chooseControl('stop')}>{t('stopPrint')}</button>
            {/if}
          </div>
        {/if}
      </div>
      {#if shownFleetAlert}
        <p class="control-status" role="alert">{t(shownFleetAlert)}</p>
      {/if}
      {#if shownControlsStatus}
        <p class="control-status" role="status">{t(shownControlsStatus)}</p>
      {/if}
      {#if controlAction && controlsActionReady}
        <div class="control-confirm" role="dialog" aria-label={t('controlConfirmTitle')}>
          <p>{t('controlConfirm', { action: t(`${controlAction}Print`), printer: label(printer), job: controlsSnapshot.current?.display_name || controlsSnapshot.jobId })}</p>
          {#if controlAction === 'stop'}
            <p class="stop-warning">{t('stopWarning')}</p>
            <label class="stop-confirm">{t('stopConfirmLabel')}
              <input name="confirm-stop" value={controlStopConfirmation} oninput={(event) => (controlStopConfirmation = event.currentTarget.value)} />
            </label>
          {/if}
          <div class="control-confirm-actions">
            <button type="button" data-action="confirm" class="primary"
              disabled={controlBusy || dispatchBusy || (controlAction === 'stop' && controlStopConfirmation !== 'stop')}
              onclick={confirmControl}>{t('controlConfirmButton')}</button>
            <button type="button" data-action="cancel" disabled={controlBusy || dispatchBusy} onclick={cancelControl}>{t('uploadCancel')}</button>
          </div>
        </div>
      {/if}
    </section>
  {/if}

  {#if shownJobImage}
    {@const title = t(shownJobImage.current ? 'jobThumbnailCurrent' : 'jobThumbnailLast')}
    <section class="panel job" aria-label={title}>
      <img data-job-thumbnail src={shownJobImage.url}
        alt={t(shownJobImage.current ? 'jobThumbnailCurrentAlt' : 'jobThumbnailLastAlt')}
        onerror={() => showJobThumbnail(null)} />
      <div>
        <h2>{title}</h2>
        <p>{t('jobThumbnailNote')}</p>
      </div>
    </section>
  {/if}

  {#if printer && selected && !uploading && !controlBusy && !controlAction && !refreshing}
    <Dispatch {host} {printer} file={selected} blocked={dispatchBlocked} {revokeReceipt}
      onLock={(locked) => (dispatchBusy = locked)}
      onStarted={() => { thumbnails?.clear(); loadControls(printer); }} />
  {/if}

  {#if camera}
    <section class="panel camera" aria-label={t('camera')}>
      <div class="bar">
        <h2>{t('camera')}</h2>
        {#if playing || !unplayable.includes(cameraStatus)}
          <button type="button" onclick={() => (playing ? stopCamera() : play())}>
            <svg viewBox="0 0 24 24" aria-hidden="true">
              <path d={playing ? 'M6 6h12v12H6Z' : 'M7 4l13 8-13 8Z'} />
            </svg>
            {t(playing ? 'cameraStop' : 'cameraPlay')}
          </button>
        {/if}
      </div>
      <p role="status">{cameraStatus ? t(cameraStatus) : ''}</p>
      <div class="screen" role="img" aria-label={t('cameraAlt')} hidden={!live}>
        <canvas bind:this={screen} width="0" height="0"></canvas>
      </div>
    </section>
  {/if}

  {#if uploadInspection?.writable || uploadStatus}
    <section class="panel upload" aria-label={t('uploadTitle')} ondragenter={dragUpload} ondragover={dragUpload}
      ondragleave={dragUpload} ondrop={dragUpload}>
      <div class="upload-head">
        <div>
          <h2>{t('uploadTitle')}</h2>
          <p>{t('uploadStockPicker')}</p>
          <p>{t('uploadLimit')}</p>
        </div>
        {#if canChooseUpload}
          <label class:dragging={uploadDragging} class="dropzone">
            <input type="file" accept=".3mf" aria-label={t('uploadChoose')} onchange={chooseUpload} />
            <strong>{t('uploadChoose')}</strong>
            <span>{t('uploadDrop')}</span>
          </label>
        {/if}
      </div>
      {#if uploadStatus === 'uploadConfirm' && uploadFile}
        <div class="upload-confirm">
          <p>{t('uploadConfirm', { printer: label(printer), name: uploadFile.name })}</p>
          <div class="upload-actions">
            <button type="button" class="primary" onclick={upload}>{t('uploadStart')}</button>
            <button type="button" onclick={() => { uploadFile = null; uploadStatus = ''; }}>{t('uploadCancel')}</button>
          </div>
        </div>
      {:else if uploadStatus === 'uploading' || uploadStatus === 'uploadVerifying'}
        <div class="upload-progress" role="status" aria-live="polite">
          <p>{t('uploadProgress', { phase: t(`uploadPhase_${uploadPhase}`), sent: size(uploadSent), total: size(uploadTotal) })}</p>
          <progress max={uploadTotal || 1} value={uploadSent}></progress>
          {#if uploadStatus === 'uploading'}
            <button type="button" disabled={uploadCancelling} onclick={stopUpload}>{t('uploadCancel')}</button>
          {/if}
        </div>
      {:else if uploadStatus}
        <p class="upload-result" role="status">{t(uploadStatus)}</p>
      {/if}
    </section>
  {/if}

  {#if status}
    <div class="notice panel">
      <p role="status">{t(status)}</p>
      {#if errors.includes(status)}
        <button type="button" disabled={controlBusy || dispatchBusy || refreshing || uploading} onclick={() => refresh()}>{t('retry')}</button>
      {/if}
    </div>
  {:else if files.length}
    <div class="columns">
      <section class="panel" aria-label={t('root')}>
        <div class="tools">
          <div class="summary">
            <h2>{t('root')}</h2>
            <span role="status">{t(visible.length === files.length ? 'count' : 'matches', {
              count: visible.length, total: files.length,
            })}</span>
          </div>
          <div class="filters">
            <input type="search" aria-label={t('search')} placeholder={t('search')} value={query} oninput={search} />
            <select aria-label={t('sort')} bind:value={sort}>
              {#each ['dateDesc', 'dateAsc', 'nameAsc', 'nameDesc', 'sizeDesc', 'sizeAsc'] as key}
                <option value={key}>{t(key)}</option>
              {/each}
            </select>
          </div>
        </div>
        {#if visible.length}
          <div class="list" role="radiogroup" aria-label={t('files')}>
            {#each visible as file (file.path)}
              <label class:current={selected === file}>
                <input type="radio" name={id} checked={selected === file} disabled={dispatchBusy || uploading || controlBusy}
                  onchange={() => select(file)} />
                <svg viewBox="0 0 24 24" aria-hidden="true">
                  <path d="M12 2 2 7l10 5 10-5L12 2ZM2 12l10 5 10-5M2 17l10 5 10-5" />
                </svg>
                <bdi>{file.name}</bdi>
                <span>{size(file.size)}</span>
              </label>
            {/each}
          </div>
        {:else}
          <p class="notice" role="status">{t('noMatches')}</p>
        {/if}
      </section>

      {#if selected}
        <section class="panel detail" aria-label={t('details')}>
          <h2><bdi>{selected.name}</bdi></h2>
          <p>{size(selected.size)}</p>
          <div class="preview" aria-live="polite">
            {#if image}
              {#key image}
                <img src={image} alt={t('previewAlt', { name: selected.name })}
                  onerror={(event) => {
                    if (event.currentTarget.src === image) {
                      select(selected);
                      previewStatus = 'noPreview';
                    }
                  }} />
              {/key}
            {:else if previewStatus}
              <p>{t(previewStatus)}</p>
            {:else}
              <button type="button" class="primary" disabled={uploading || dispatchBusy} onclick={preview} aria-describedby="{id}-cost">
                <svg viewBox="0 0 24 24" aria-hidden="true">
                  <rect x="3" y="3" width="18" height="18" rx="2" />
                  <circle cx="8.5" cy="8.5" r="1.5" />
                  <path d="m4 19 5-5 3 3 5-6 4 4" />
                </svg>
                {t('preview')}
              </button>
              <p id="{id}-cost">{t('cost')}</p>
            {/if}
          </div>
        </section>
      {/if}
    </div>
  {/if}
</div>

<style>
  .browser {
    container-type: inline-size;
    box-sizing: border-box;
    width: 100%;
    min-width: 0;
    padding: clamp(.75rem, 1.5vw, 1.75rem);
    color: var(--foreground, CanvasText);
    font-size: .9375rem;
    line-height: 1.45;
    overflow-wrap: anywhere;
    --line: 1px solid var(--border, #8886);
  }
  h1, h2, p { margin: 0; }
  h1 { font-size: 1.5rem; font-weight: 700; }
  h2 { font-size: 1rem; font-weight: 650; }
  header, .title, .controls, .summary, .filters, button {
    display: flex;
    align-items: center;
    gap: .65rem;
  }
  header, .summary { justify-content: space-between; flex-wrap: wrap; }
  header { margin-bottom: 1rem; }
  .title { flex-wrap: wrap; }
  svg { width: 1.2rem; height: 1.2rem; fill: none; stroke: currentColor; stroke-width: 1.75;
    stroke-linecap: round; stroke-linejoin: round; flex: none; }
  .title svg { width: 1.75rem; height: 1.75rem; }
  .badge { padding: .15rem .5rem; border-radius: .4rem; font-size: .8rem; font-weight: 600;
    background: var(--card, Canvas); border: var(--line); }
  .controls { max-width: 100%; min-width: 0; }
  .controls :is(select, bdi) { max-width: 20rem; }
  button, select, input[type=search] {
    box-sizing: border-box;
    min-height: 2.65rem;
    min-width: 0;
    font: inherit;
    color: inherit;
    background: var(--card, Canvas);
    border: 1px solid var(--input, #888);
    border-radius: .5rem;
    padding: .45rem .7rem;
  }
  button, select, label { cursor: pointer; }
  button { flex: none; justify-content: center; font-weight: 600; }
  button:disabled { cursor: default; opacity: .65; }
  button:enabled:hover { background: var(--secondary-hovered, #8882); }
  button.primary { background: var(--primary-fill, #fa6831); color: var(--primary-foreground, #111);
    border-color: transparent; padding-inline: 1.25rem; }
  button.primary:hover { background: var(--primary-hovered, #ff7b4a); }
  :is(button, select, input):focus-visible, label:has(:focus-visible) {
    outline: 2px solid var(--ring, #4e81f8); outline-offset: 2px;
  }
  .columns { display: grid; grid-template-columns: minmax(0, 3fr) minmax(0, 2fr); gap: 1rem; align-items: start; }
  .panel { background: var(--card, Canvas); border: var(--line); border-radius: .8rem; min-width: 0; }
  .columns > :only-child { grid-column: 1 / -1; }
  .tools, .detail { padding: 1rem; }
  .summary { margin-bottom: .75rem; }
  .summary span, .detail > p, .list label span, .preview p { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .filters input { flex: 1 1 12rem; }
  .filters select { flex: 0 0 auto; }
  .list { max-height: 60dvh; overflow: auto; border-top: var(--line); border-radius: 0 0 .75rem .75rem; }
  .list label { display: grid; grid-template-columns: auto minmax(0, 1fr) auto; gap: .7rem; align-items: center;
    padding: .85rem 1rem; position: relative; }
  .list label + label { border-top: var(--line); }
  .list label:hover { background: var(--accent, #8882); }
  .list label input { position: absolute; width: 1px; height: 1px; opacity: 0; }
  .list label:has(:focus-visible) { outline-offset: -3px; }
  .list label bdi { overflow: hidden; text-overflow: ellipsis; white-space: pre; }
  .list label span { font-variant-numeric: tabular-nums; white-space: nowrap; }
  .list label.current { background: var(--selected, #4e81f82b); color: var(--selected-foreground, inherit);
    box-shadow: inset .2rem 0 var(--control-on, #4e81f8); font-weight: 600; }
  .list label.current span { color: inherit; }
  .controls-panel { margin-bottom: 1rem; padding: .8rem 1rem; }
  .job { display: flex; align-items: center; gap: .9rem; margin-bottom: 1rem; padding: .8rem 1rem; }
  .job img { flex: none; width: 6rem; height: 6rem; object-fit: contain; border: var(--line); border-radius: .55rem;
    background: var(--surface, #8881); }
  .job div { min-width: 0; }
  .job p { color: var(--muted-foreground, inherit); font-size: .875rem; margin-top: .25rem; }
  .hms { margin-bottom: 1rem; padding: .8rem 1rem; }
  .hms.lens { border-inline-start: .3rem solid var(--warning, #c80); }
  .hms.blocking { border-inline-start: .3rem solid var(--destructive, #c33); }
  .hms p { margin-top: .25rem; font-size: .875rem; }
  .hms ul { margin: .4rem 0 0; padding-inline-start: 1.2rem; font-size: .875rem; }
  .hms code { font-weight: 600; white-space: nowrap; }
  .controls-panel p { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .control-actions, .control-confirm-actions { display: flex; flex-wrap: wrap; align-items: center; gap: .65rem; }
  .control-actions .danger { border-color: var(--destructive, #c33); }
  .control-confirm { margin-top: .8rem; padding-top: .8rem; border-top: var(--line); }
  .control-confirm > p { margin-bottom: .65rem; }
  .stop-confirm { display: flex; flex-wrap: wrap; align-items: center; gap: .5rem; margin-bottom: .65rem; }
  .stop-confirm input { min-height: 2.4rem; font: inherit; color: inherit; background: var(--card, Canvas);
    border: 1px solid var(--input, #888); border-radius: .5rem; padding: .4rem .6rem; }
  .camera { margin-bottom: 1rem; padding: .6rem 1rem; }
  .upload { margin-bottom: 1rem; padding: 1rem; }
  .upload-head, .upload-actions, .upload-progress { display: flex; flex-wrap: wrap; align-items: center; gap: .65rem; }
  .upload-head { justify-content: space-between; }
  .upload-head p, .upload-result { color: var(--muted-foreground, inherit); font-size: .875rem; margin-top: .25rem; }
  .dropzone { box-sizing: border-box; position: relative; width: min(100%, 22rem); min-width: 0; min-height: 5.5rem; display: grid;
    grid-template-columns: minmax(0, 1fr); place-items: center; align-content: center; gap: .25rem;
    text-align: center; overflow-wrap: anywhere; font: inherit; color: inherit;
    background: var(--card, Canvas); border: 2px dashed var(--input, #888); border-radius: .6rem; padding: .7rem 1rem; cursor: pointer; }
  .dropzone span, .dropzone strong { pointer-events: none; }
  .dropzone span { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .dropzone input { position: absolute; inset: 0; z-index: 1; width: 100%; height: 100%; opacity: 0; cursor: pointer; }
  .dropzone:has(:focus-visible), .dropzone.dragging { outline: 2px solid var(--ring, #4e81f8); outline-offset: 2px; }
  .dropzone.dragging { background: var(--accent, #8882); }
  .upload-confirm, .upload-progress { margin-top: .8rem; }
  .upload-confirm p { overflow-wrap: anywhere; }
  .upload-progress { justify-content: flex-start; }
  .upload-progress p { flex: 1 1 100%; }
  .upload-progress progress { flex: 1 1 12rem; min-width: 8rem; }
  .bar { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: .65rem; }
  .camera p { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .camera p:not(:empty) { margin-top: .5rem; }
  .screen { margin-top: .6rem; border-radius: .55rem; overflow: hidden; background: #000; }
  canvas { display: block; width: 100%; height: auto; max-height: 50dvh; object-fit: contain; }
  .detail h2 { white-space: pre-wrap; margin-bottom: .25rem; }
  .notice, .preview { display: grid; place-items: center; align-content: center; text-align: center;
    padding: 1.5rem 1rem; min-height: 10rem; gap: .9rem; }
  .notice p { max-width: 48ch; }
  .preview { background: var(--surface, #8881); border-radius: .55rem; margin-top: 1rem; min-height: 14rem; }
  .preview p { max-width: 34ch; text-wrap: pretty; }
  .preview img { width: 100%; max-height: 48dvh; object-fit: contain; }
  @container (width < 48rem) {
    .columns { grid-template-columns: minmax(0, 1fr); gap: .75rem; }
    .list { max-height: clamp(9rem, 30dvh, 18rem); }
    .preview { min-height: 8rem; padding-block: 1rem; }
    .preview img { max-height: 22dvh; }
    canvas { max-height: 35dvh; }
  }
  @container (width < 32rem) {
    .controls { width: 100%; justify-content: space-between; }
    .controls select { flex: 1; }
    .filters { flex-wrap: wrap; gap: .45rem; }
    .filters input { flex-basis: 9rem; font-size: 1rem; }
    .filters select { flex: 1 1 auto; }
    .tools, .detail, .list label { padding: .75rem; }
    .camera, .controls-panel, .hms, .job { padding: .5rem .75rem; }
    .job img { width: 4.5rem; height: 4.5rem; }
    .upload { padding: .75rem; }
    .upload-head { align-items: stretch; }
    .dropzone { width: 100%; }
  }
</style>
