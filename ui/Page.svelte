<script>
  import { onMount, tick, untrack } from 'svelte';
  import { cameraEnabled, cameraSupport, playCamera } from './camera.js';
  import { compareSlices, inspect, listPrinters, loadPreview } from './reader.js';
  import { controlAlert, controlsOutdated, readControls, sendControl } from './controls.js';
  import { uploadSlice, validFile } from './upload.js';
  import { activeJob, alertKey, currentDevices, dispatchAlert, hmsReport, jobThumbnails, observedStages, occupied,
    printerStatus, revokesReceipt, stageName, watchDevice } from './dispatch.js';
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
  // When the controls were read, and what the fleet showed then.
  let controlsMark = $state.raw(null);
  let controlBusy = $state(false);
  let dispatchBusy = $state(false);
  // Layout only: narrow screens show the list or the selected file. It never starts or revives a request.
  let picked = $state(false);
  let arrowing = false;
  let cameraOpen = $state(false);
  let dispatchView = $state();
  let dispatchStatus = $state('');
  let reviewing = $state(false);
  // An uncertain start outlives file, view and automatic reloads; a requested refresh or a confirmed start ends it.
  let startUncertain = $state(false);
  let changeButton = $state();
  let library = $state();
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
  // The watch's last good read and the fleet row's job and state then. Stage observations come only from it.
  let stageRead = $state.raw(null);
  // Bumped whenever the page is hidden or returns: a read requested before that brings no stage observations.
  let visibility = 0;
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

  function fleetStage() {
    const live = printer && host.fleet?.device?.(printer.id);
    return live ? JSON.stringify([live.connected, live.retired, live.capability_epoch, live.state?.['/job/id'],
      live.state?.['/state'], live.state?.['/bambu/gcode_state'], live.job?.id, live.job?.device_job_id,
      live.job?.running]) : null;
  }

  // What was read before the page was hidden is not shown again; the watch's next read replaces it.
  function forgetStages() {
    visibility++;
    stageRead = null;
  }

  // Taken before a read starts, so a fleet change during the read still applies.
  function mark() {
    return untrack(() => ({ order: ++reads, fleetKey: alertKey(fleetRow()), jobKey: fleetJob(),
      stageKey: fleetStage(), visibility }));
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
        visible: () => {
          const shown = !document.hidden && (root?.checkVisibility?.() ?? true);
          if (!shown) forgetStages();
          return shown;
        },
        before: mark,
        onDevice: (read, before) => {
          observe(read, before);
          if (before.visibility === visibility) stageRead = { device: read, key: before.stageKey };
        },
        onStale: () => {
          stageRead = null;
          watched.clear();
        },
      });
      return () => {
        stop();
        stageRead = null;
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
  const printerOccupied = $derived(current.some(occupied));
  // Any report newer than the controls can retire them. A fleet row counts only once it changes after their read.
  const controlsStale = $derived.by(() => {
    if (!controlsSnapshot || !controlsMark) return false;
    const fresh = seen?.device.id === printer?.id && seen.order >= controlsMark.order ? seen.device : null;
    const row = printer && host.fleet?.device?.(printer.id);
    const moved = row && (fleetJob() !== controlsMark.jobKey
      || alertKey(row.state ? row : null) !== controlsMark.fleetKey);
    return controlsOutdated(controlsSnapshot, fresh)
      || !!moved && (row.connected === false || !!row.state && controlsOutdated(controlsSnapshot, row));
  });
  const controlsReady = $derived(!fleetAlert && !controlsStale && controlsSnapshot?.phase === 'ready');
  $effect(() => {
    // A command in flight makes its own fresh read and comparison; leave it alone.
    if (controlsStale && !controlBusy) {
      controlsSnapshot = null;
      controlsStatus = '';
      cancelControl();
    }
  });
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
  // The newest evidence: a changed fleet row follows the fresh read it differs from.
  const latest = $derived(current.at(-1) ?? null);
  const offline = $derived.by(() => {
    if (!printer) return false;
    const row = host.fleet?.device?.(printer.id);
    return row ? row.connected === false : printer.connected === false && !latest;
  });
  const headerStatus = $derived(!printer ? ''
    : printerStatus(latest, { offline, attention: hmsBlocking || !!shownFleetAlert }));
  const job = $derived(offline ? null : activeJob(latest, controlsSnapshot?.current?.display_name));
  const currentImage = $derived(shownJobImage?.current ? shownJobImage : null);
  const lastImage = $derived(shownJobImage && !shownJobImage.current ? shownJobImage : null);
  // A newer report naming another job or print state retires the watch's observations until its next read.
  const stages = $derived.by(() => {
    if (offline || !stageRead || stageRead.device.id !== printer?.id || stageRead.key !== fleetStage()) return null;
    const read = observedStages(stageRead.device);
    return read && (!latest || latest.state?.['/job/id'] === read.jobId
      && latest.state['/bambu/gcode_state'] === read.gcode
      && (latest.job?.device_job_id ?? read.jobId) === read.jobId) ? read : null;
  });
  // A fleet row that moves on, a disconnect included, drops the read for good: moving back never revives it.
  $effect(() => {
    if (stageRead && stageRead.key !== fleetStage()) stageRead = null;
  });
  const liveStages = $derived(stages?.active ? stages : null);
  const lastStages = $derived(stages && !stages.active && !job ? stages : null);
  const activeCard = $derived(!!(job || controlsReady || currentImage || liveStages));
  // These explain why a running job has no controls. Anything else then only asks for a new read.
  const explained = ['controlSent', 'controlsNotReady', 'controlsDisabled', 'controlsUnavailable', 'controlsTimeout',
    'controlsChanged', 'controlsRefused', 'controlsUncertain'];
  const alerts = ['controlsAlert', 'controlsAmsMappingFailed', 'controlsJobCanceled'];
  const controlsMissing = $derived(!!job && !controlsReady && !controlBusy && !refreshing && !fleetAlert
    && controlsStatus !== 'loadingControls' && !explained.includes(shownControlsStatus));
  // An idle printer needs no message about the controls it doesn't have, nor a cleared alert a lasting one.
  const controlsMessage = $derived(controlsMissing ? 'controlsStale' : shownControlsStatus === 'controlsIdle'
    || !fleetAlert && alerts.includes(shownControlsStatus) ? '' : shownControlsStatus);
  const dispatchMounted = $derived(!!(printer && selected && !uploading && !controlBusy && !controlAction
    && !refreshing));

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

  function timeLeft(seconds) {
    const minutes = Math.max(1, Math.round(seconds / 60));
    return minutes < 60 ? t('timeLeftMinutes', { minutes })
      : t('timeLeftHours', { hours: Math.floor(minutes / 60), minutes: minutes % 60 });
  }

  // Radios fire a click while the arrow keys move through them. Only a deliberate choice leaves the list.
  function listKey(event) {
    arrowing = event.key.startsWith('Arrow');
    if ((event.key === 'Enter' || event.key === ' ') && event.target.checked) {
      event.preventDefault();
      openFile();
    }
  }

  async function openFile() {
    if (arrowing) return;
    picked = true;
    await tick();
    // Only rendered on a narrow screen; elsewhere this does nothing and focus stays in the list.
    changeButton?.focus();
  }

  async function changeFile() {
    if (dispatchBusy) return;
    dispatchView?.revoke();
    picked = false;
    await tick();
    (library?.querySelector('input[type=radio]:checked') ?? library?.querySelector('input[type=search]'))?.focus();
  }

  function viewDispatch(view) {
    dispatchStatus = view.status;
    reviewing = view.reviewing;
    // A review or start stays on screen when the window narrows.
    if (view.reviewing || view.status === 'dispatchStarting') picked = true;
    if (view.status === 'dispatchStarted') startUncertain = false;
    if (view.status === 'dispatchUncertain') startUncertain = true;
  }

  // Only the person's own refresh or retry dismisses an uncertain start.
  function requestRefresh() {
    startUncertain = false;
    refresh();
  }

  function toggleCamera() {
    if (cameraOpen) stopCamera();
    cameraOpen = !cameraOpen;
    if (cameraOpen && camera) cameraStatus = cameraSupport();
  }

  // A preview depends on its selection, and the selection on a fresh listing. Only one read can be current.
  function select(file) {
    request?.abort();
    if (image) URL.revokeObjectURL(image);
    image = '';
    selected = file;
    if (!file) picked = false;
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
    // Anything but files is left alone, so text can still be dragged into the search field.
    if (!event.dataTransfer?.types.includes('Files') && !uploadDragging) return;
    if (!uploadInspection?.writable && !uploadStatus) return;
    event.preventDefault();
    event.stopPropagation();
    if (event.type === 'dragleave' && event.currentTarget.contains(event.relatedTarget)) return;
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
    cameraOpen = false;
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
    controlsMark = null;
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
      controlsMark = before;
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
    if (!selected || previewStatus || image || uploading || dispatchBusy || host.signal.aborted) return;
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
      // A preview never resets the page under a review or a start.
      if (dispatchBusy) previewStatus = '';
      else if (error?.code === 'noPreview' || error?.code === 'tooLarge') previewStatus = error.code;
      else reset(errors.includes(error?.code) ? error.code : 'unavailable');
    }
  }

  function search(event) {
    query = event.currentTarget.value;
    // Changing the selection would abandon a review or a start in flight, and with it the start's outcome.
    if (!dispatchBusy && !visible.includes(selected)) select(visible[0]);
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

<svelte:document onvisibilitychange={forgetStages} />

<div class="browser" bind:this={root}>
  <header>
    <div class="identity">
      {#if printers.length > 1 || (printers.length && !printer)}
        <h1 class="hidden-title">{t('title')}</h1>
        <select aria-label={t('printer')} disabled={uploading || controlBusy || dispatchBusy}
          onchange={(event) => refresh(printers[event.currentTarget.value])}>
          {#if !printer}
            <option value="" disabled selected>{t('choosePrinter')}</option>
          {/if}
          {#each printers as device, i}
            <option value={i} selected={device === printer}>{label(device)}</option>
          {/each}
        </select>
      {:else if printer}
        <h1><bdi>{label(printer)}</bdi></h1>
      {:else}
        <h1>{t('title')}</h1>
      {/if}
      {#if headerStatus}
        <span class="status" data-printer-status data-state={headerStatus}>{t(headerStatus)}</span>
      {/if}
    </div>
    <div class="controls">
      {#if camera}
        <button type="button" data-camera-toggle aria-expanded={cameraOpen} onclick={toggleCamera}>
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <path d="M3 7h11v10H3Z M14 10l7-3v10l-7-3" />
          </svg>
          {t('camera')}
        </button>
      {/if}
      <button type="button" disabled={refreshing || uploading || controlBusy || dispatchBusy}
        onclick={() => requestRefresh()}>
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <path d="M21 4v6h-6m6 0a9 9 0 1 0-2 8" />
        </svg>
        {t('refresh')}
      </button>
    </div>
  </header>

  {#if startUncertain && (dispatchStatus !== 'dispatchUncertain' || !picked)}
    <section class="panel alert blocking" data-start-uncertain role="alert">
      <h2>{t('startUncertainTitle')}</h2>
      <p>{t('dispatchUncertain')}</p>
    </section>
  {/if}

  {#if hmsLensNotice}
    <section class="panel alert hms lens" data-hms-lens role="status">
      <h2>{t('hmsLensTitle')}</h2>
      <p>{t('hmsLensShort')}</p>
      <p class="impact">{t(hmsLensRestricted || dispatchBlocked ? 'hmsLensControls' : 'hmsLensReview')}</p>
      <details>
        <summary>{t('hmsDetails')}</summary>
        <p><code>{hmsReports.find((report) => report.lensOnly).issues[0].code}</code> {t('hmsLens')}</p>
      </details>
    </section>
  {:else if hmsBlocking}
    <section class="panel alert hms blocking" data-hms-blocking role="alert">
      <h2>{t('hmsTitle')}</h2>
      <p>{t('hmsGuidance')}</p>
      {#if shownFleetAlert && shownFleetAlert !== 'controlsAlert'}
        <p class="control-status">{t(shownFleetAlert)}</p>
      {/if}
      <p class="impact">{t('hmsImpact')}</p>
      <details open>
        <summary>{t('hmsDetails')}</summary>
        <ul>
          {#each hmsIssues as issue (issue.code)}
            <li><code>{issue.code}</code> {t(issue.advice)}</li>
          {/each}
          {#if hmsUnreadable}
            <li>{t('hmsUnreadable')}</li>
          {/if}
        </ul>
      </details>
    </section>
  {/if}

  <!-- Separate from the HMS notices: a lens notice must never hide another reported alert. -->
  {#if shownFleetAlert && !hmsBlocking}
    <section class="panel alert blocking" data-printer-alert>
      <h2>{t('statusAttention')}</h2>
      <p class="control-status" role="alert">{t(shownFleetAlert)}</p>
      <p class="impact">{t('hmsImpact')}</p>
    </section>
  {/if}

  {#if camera}
    <section class="panel camera" aria-label={t('camera')} hidden={!cameraOpen}>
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

  {#if activeCard}
    <section class="panel job active controls-panel"
      aria-label={t(job || currentImage || liveStages ? 'jobThumbnailCurrent' : 'printControlsTitle')}>
      <div class="job-main">
        {#if currentImage}
          <img data-job-thumbnail src={currentImage.url} alt={t('jobThumbnailCurrentAlt')}
            title={t('jobThumbnailNote')} onerror={() => showJobThumbnail(null)} />
        {/if}
        <div class="job-info">
          {#if job || currentImage || liveStages}
            <p class="tag">{t('jobThumbnailCurrent')}{job && job.progress !== null
              ? ` · ${t('jobProgress', { percent: job.progress })}` : ''}</p>
          {:else}
            <p class="tag">{t('printControlsTitle')}</p>
          {/if}
          {#if job?.name}
            <h2><bdi>{job.name}</bdi></h2>
          {/if}
          {#if job && job.progress !== null}
            <progress max="100" value={job.progress} aria-label={t('jobThumbnailCurrent')}></progress>
          {/if}
          {#if job && job.remaining}
            <p>{timeLeft(job.remaining)}</p>
          {/if}
          {#if liveStages}
            <p data-stage-current data-code={liveStages.current}>
              {t('stageCurrent', { stage: stageName(t, liveStages.current) })}</p>
          {/if}
        </div>
        {#if controlsReady}
          <div class="control-actions" role="group" aria-label={t('printControlsActions')}>
            {#if controlsSnapshot.available.pause}
              <button type="button" data-action="pause" disabled={controlBusy || dispatchBusy || uploading || refreshing}
                onclick={() => chooseControl('pause')}>{t('pausePrint')}</button>
            {/if}
            {#if controlsSnapshot.available.resume}
              <button type="button" data-action="resume" disabled={controlBusy || dispatchBusy || uploading || refreshing}
                onclick={() => chooseControl('resume')}>{t('resumePrint')}</button>
            {/if}
            {#if controlsSnapshot.available.stop}
              <button type="button" class="danger" data-action="stop"
                disabled={controlBusy || dispatchBusy || uploading || refreshing}
                onclick={() => chooseControl('stop')}>{t('stopPrint')}</button>
            {/if}
          </div>
        {/if}
      </div>
      {#if liveStages}
        <div class="stages">
          {@render stageSeen(liveStages)}
          {@render stageHistory(liveStages)}
        </div>
      {/if}
      {#if controlsReady}
        <p class="guidance">{t('printControlsGuidance')}</p>
      {/if}
      {#if controlsMessage}
        <p class="control-status" role="status">{t(controlsMessage)}</p>
      {/if}
      {#if controlsMissing}
        <button type="button" data-controls-refresh disabled={dispatchBusy || uploading}
          onclick={() => loadControls(printer)}>{t('controlsReload')}</button>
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
  {:else if controlsMessage}
    <section class="panel controls-panel message" aria-label={t('printControlsTitle')}>
      <p class="control-status" role="status">{t(controlsMessage)}</p>
    </section>
  {/if}

  {#if lastImage || lastStages}
    <section class="panel job last" aria-label={t('jobThumbnailLast')}>
      {#if lastImage}
        <img data-job-thumbnail src={lastImage.url} alt={t('jobThumbnailLastAlt')}
          onerror={() => showJobThumbnail(null)} />
      {/if}
      <div class="job-info">
        <h2>{t('jobThumbnailLast')}</h2>
        {#if lastImage}
          <p>{t('jobThumbnailNote')}</p>
        {/if}
        {#if lastStages}
          {@render stageHistory(lastStages)}
        {/if}
      </div>
    </section>
  {/if}

  {#if status && status !== 'empty'}
    <div class="notice panel">
      <p role="status">{t(status)}</p>
      {#if errors.includes(status)}
        <button type="button" disabled={controlBusy || dispatchBusy || refreshing || uploading}
          onclick={() => requestRefresh()}>{t('retry')}</button>
      {/if}
    </div>
  {/if}

  {#if files.length || status === 'empty' || uploadInspection?.writable || uploadStatus}
    <div class="columns" data-picked={picked && selected ? 'yes' : 'no'}>
      <!-- The whole library is the drop target; the picker below is the keyboard route. -->
      <section class="panel lib" aria-label={t('root')} bind:this={library} ondragenter={dragUpload}
        ondragover={dragUpload} ondragleave={dragUpload} ondrop={dragUpload}>
        <div class="tools">
          <div class="summary">
            <h2>{t('title')}</h2>
            {#if files.length}
              <span role="status">{t(visible.length === files.length ? 'count' : 'matches', {
                count: visible.length, total: files.length,
              })}</span>
            {/if}
            <span class="badge">{t(uploadInspection?.writable ? 'browser' : 'readOnly')}</span>
          </div>
          {#if files.length}
            <div class="filters">
              <input type="search" aria-label={t('search')} placeholder={t('search')} value={query} oninput={search} />
              <select aria-label={t('sort')} bind:value={sort}>
                {#each ['dateDesc', 'dateAsc', 'nameAsc', 'nameDesc', 'sizeDesc', 'sizeAsc'] as key}
                  <option value={key}>{t(key)}</option>
                {/each}
              </select>
            </div>
          {/if}
        </div>

        {#if uploadInspection?.writable || uploadStatus}
          <div class="upload" role="group" aria-label={t('uploadTitle')}>
            {#if canChooseUpload}
              <label class:dragging={uploadDragging} class="dropzone">
                <input type="file" accept=".3mf" aria-label={t('uploadChoose')} onchange={chooseUpload} />
                <strong>{t('uploadChoose')}</strong>
                <span>{t('uploadDrop')}</span>
              </label>
            {/if}
            {#if uploadStatus === 'uploadConfirm' && uploadFile}
              <div class="upload-confirm">
                <p>{t('uploadConfirm', { printer: label(printer), name: uploadFile.name })}</p>
                <div class="upload-actions">
                  <button type="button" class="primary" onclick={upload}>{t('uploadStart')}</button>
                  <button type="button" onclick={() => { uploadFile = null; uploadStatus = ''; }}>
                    {t('uploadCancel')}</button>
                </div>
              </div>
            {:else if uploadStatus === 'uploading' || uploadStatus === 'uploadVerifying'}
              <div class="upload-progress" role="status" aria-live="polite">
                <p>{t('uploadProgress', { phase: t(`uploadPhase_${uploadPhase}`), sent: size(uploadSent),
                  total: size(uploadTotal) })}</p>
                <progress max={uploadTotal || 1} value={uploadSent}></progress>
                {#if uploadStatus === 'uploading'}
                  <button type="button" disabled={uploadCancelling} onclick={stopUpload}>{t('uploadCancel')}</button>
                {/if}
              </div>
            {:else if uploadStatus}
              <p class="upload-result" role="status">{t(uploadStatus)}</p>
            {/if}
            {#if uploadInspection?.writable}
              <p class="upload-note">{t('uploadStockPicker')} {t('uploadLimit')}</p>
            {/if}
          </div>
        {/if}

        {#if status === 'empty'}
          <div class="notice">
            <p role="status">{t(status)}</p>
          </div>
        {:else if files.length && visible.length}
          <div class="list" role="radiogroup" aria-label={t('files')}>
            {#each visible as file (file.path)}
              <label class:current={selected === file}>
                <input type="radio" name={id} checked={selected === file}
                  disabled={dispatchBusy || uploading || controlBusy} onchange={() => select(file)}
                  onclick={openFile} onkeydown={listKey} onkeyup={() => (arrowing = false)}
                  onpointerdown={() => (arrowing = false)} />
                <svg viewBox="0 0 24 24" aria-hidden="true">
                  <path d="M12 2 2 7l10 5 10-5L12 2ZM2 12l10 5 10-5M2 17l10 5 10-5" />
                </svg>
                <bdi>{file.name}</bdi>
                <span>{size(file.size)}</span>
              </label>
            {/each}
          </div>
        {:else if files.length}
          <p class="notice" role="status">{t('noMatches')}</p>
        {/if}
      </section>

      {#if selected}
        <section class="panel detail" aria-label={t('details')} onfocusin={() => (picked = true)}>
          <button type="button" class="back" data-change-file disabled={dispatchBusy} bind:this={changeButton}
            onclick={changeFile}>‹ {t('title')} · {t('changeFile')}</button>
          <div class="detail-head">
            <span class="tag">{t(reviewing ? 'printReview' : 'selectedFile')}</span>
            <small>{size(selected.size)}</small>
          </div>
          <h2><bdi>{selected.name}</bdi></h2>
          {#if dispatchMounted}
            <Dispatch {host} {printer} file={selected} name={label(printer)} blocked={dispatchBlocked}
              occupied={printerOccupied} {revokeReceipt} preview={previewArea} bind:this={dispatchView}
              onReview={() => select(selected)} onView={viewDispatch}
              onLock={(locked) => (dispatchBusy = locked)}
              onStarted={() => { thumbnails?.clear(); loadControls(printer); }} />
          {:else}
            {@render previewArea()}
          {/if}
          {#if dispatchBlocked}
            <p class="held">{t('dispatchBlockedHint')}</p>
          {:else if job && ['statusPrinting', 'statusPaused'].includes(headerStatus)
              && dispatchStatus !== 'dispatchStarted'}
            <p class="note">{t('reviewBusyHint')}</p>
          {/if}
        </section>
      {:else if files.length}
        <div class="panel detail notice placeholder">
          <h2>{t('selectFile')}</h2>
          <p>{t('selectFileHint')}</p>
        </div>
      {/if}
    </div>
  {/if}
</div>

{#snippet stageSeen(observed)}
  <p data-stage-seen>{observed.seen.length
    ? t('stageSeen', { stages: observed.seen.map(code => stageName(t, code)).join(', ') }) : t('stageSeenNone')}</p>
{/snippet}

<!-- A finished job keeps everything behind the disclosure; a running one already shows the key stages above it. -->
{#snippet stageHistory(observed)}
  <details class="stage-history" data-stage-history>
    <summary>{t('stageHistory')}</summary>
    {#if !observed.active}
      {@render stageSeen(observed)}
    {/if}
    {#if observed.truncated}
      <p>{t('stageTruncated')}</p>
    {/if}
    {#if observed.recent.length}
      <!-- The explicit role keeps Safari announcing a list without markers as one. -->
      <ol role="list" aria-label={t('stageHistory')}>
        {#each observed.recent as code}
          <li data-code={code}>{stageName(t, code)}</li>
        {/each}
      </ol>
    {:else}
      <p>{t('stageHistoryEmpty')}</p>
    {/if}
    <p>{t('stageNote')}</p>
  </details>
{/snippet}

{#snippet previewArea()}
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
      <span class="stamp">{t('previewStamp')}</span>
    {:else if previewStatus}
      <p>{t(previewStatus)}</p>
    {:else}
      <button type="button" data-preview-only disabled={uploading || dispatchBusy} onclick={preview}
        aria-describedby="{id}-cost">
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
{/snippet}

<style>
  .browser {
    container-type: inline-size;
    box-sizing: border-box;
    width: 100%;
    max-width: 78rem;
    margin-inline: auto;
    min-width: 0;
    padding: clamp(.75rem, 1.5vw, 1.75rem);
    color: var(--foreground, CanvasText);
    font-size: .9375rem;
    line-height: 1.45;
    overflow-wrap: anywhere;
    --line: 1px solid var(--border, #8886);
  }
  h1, h2, p, ul { margin: 0; }
  h1 { font-size: 1.35rem; font-weight: 700; min-width: 0; }
  h2 { font-size: 1rem; font-weight: 650; }
  [hidden] { display: none !important; }
  header, .identity, .controls, .summary, .filters, button {
    display: flex;
    align-items: center;
    gap: .65rem;
  }
  header { justify-content: space-between; flex-wrap: wrap; margin-bottom: 1rem; }
  .identity { flex-wrap: wrap; min-width: 0; }
  .identity select { max-width: 20rem; font-weight: 700; }
  .hidden-title { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
  .controls { flex-wrap: wrap; max-width: 100%; min-width: 0; }
  .status, .badge { padding: .15rem .6rem; border-radius: 2rem; font-size: .8rem; font-weight: 600; border: var(--line); }
  .status::before { content: ''; display: inline-block; width: .45rem; height: .45rem; margin-right: .35rem;
    border-radius: 50%; background: currentColor; vertical-align: middle; }
  .status:is([data-state=statusIdle], [data-state=statusPrinting], [data-state=statusFinished]) {
    background: var(--success-surface, transparent); color: var(--success-text, inherit); border-color: transparent; }
  .status[data-state=statusPaused] { background: var(--warning-surface, transparent);
    color: var(--warning-text, inherit); border-color: transparent; }
  .status:is([data-state=statusAttention], [data-state=statusError]) {
    background: var(--destructive-surface, transparent); color: var(--destructive-text, inherit);
    border-color: var(--destructive, #c33); }
  svg { width: 1.2rem; height: 1.2rem; fill: none; stroke: currentColor; stroke-width: 1.75;
    stroke-linecap: round; stroke-linejoin: round; flex: none; }
  button, select, input[type=search] {
    box-sizing: border-box;
    min-height: 2.65rem;
    min-width: 0;
    max-width: 100%;
    font: inherit;
    color: inherit;
    background: var(--card, Canvas);
    border: 1px solid var(--input, #888);
    border-radius: .5rem;
    padding: .45rem .7rem;
  }
  button, select, label, summary { cursor: pointer; }
  button { flex: none; justify-content: center; font-weight: 600; }
  button:disabled { cursor: default; opacity: .65; }
  button:enabled:hover { background: var(--secondary-hovered, #8882); }
  button.primary { background: var(--primary-fill, #fa6831); color: var(--primary-foreground, #111);
    border-color: transparent; padding-inline: 1.25rem; }
  button.primary:hover { background: var(--primary-hovered, #ff7b4a); }
  :is(button, select, input, summary):focus-visible, label:has(:focus-visible) {
    outline: 2px solid var(--ring, #4e81f8); outline-offset: 2px;
  }
  .panel { box-sizing: border-box; background: var(--card, Canvas); border: var(--line); border-radius: .8rem;
    min-width: 0; }
  .alert, .camera, .job, .controls-panel, .notice.panel { margin-bottom: 1rem; }
  .alert { padding: .8rem 1rem; font-size: .875rem; }
  .alert.lens { border-color: var(--warning, #c80); background: var(--warning-surface, var(--card, Canvas));
    border-inline-start-width: .3rem; }
  .alert.blocking { border-color: var(--destructive, #c33); background: var(--destructive-surface, var(--card, Canvas));
    border-inline-start-width: .3rem; }
  .alert h2 { font-size: .95rem; }
  .alert.lens h2 { color: var(--warning-text, inherit); }
  .alert.blocking h2 { color: var(--destructive-text, inherit); }
  .alert p { margin-top: .25rem; }
  .alert .impact { font-weight: 650; }
  .alert details { margin-top: .35rem; }
  .alert ul { margin-top: .35rem; padding-inline-start: 1.2rem; }
  .alert code { font-weight: 600; white-space: nowrap; }
  .camera { padding: .6rem 1rem; }
  .bar { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: .65rem; }
  .camera p { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .camera p:not(:empty) { margin-top: .5rem; }
  .screen { margin-top: .6rem; border-radius: .55rem; overflow: hidden; background: #000; }
  canvas { display: block; width: 100%; height: auto; max-height: 50dvh; object-fit: contain; }
  .controls-panel, .job.last { padding: .8rem 1rem; }
  .job.active { border-color: var(--control-on, #4e81f8); }
  .job-main, .job.last { display: flex; flex-wrap: wrap; align-items: center; gap: .9rem; }
  .job img { flex: none; width: 6rem; height: 6rem; object-fit: contain; border: var(--line); border-radius: .55rem;
    background: var(--surface, #8881); }
  .job.last { background: var(--surface, var(--card, Canvas)); }
  .job.last img { width: 4rem; height: 4rem; }
  .job-info { flex: 1 1 10rem; min-width: 0; }
  .job-info p, .guidance, .control-status { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .job-info progress { display: block; width: 100%; height: .5rem; margin-block: .35rem;
    accent-color: var(--progress, var(--control-on, #4e81f8)); }
  .stages { margin-top: .5rem; }
  .stages > p, .stage-history { color: var(--muted-foreground, inherit); font-size: .875rem; }
  .stage-history summary { padding-block: .35rem; }
  /* One trail in reading order. Each arrow is part of the item it leads to, so that it wraps with it. */
  .stage-history ol { display: flex; flex-wrap: wrap; gap: .15rem .4em; margin: .25rem 0; padding: 0;
    list-style: none; }
  /* The second declaration hides the arrow from screen readers where the browser supports alternative text. */
  .stage-history li + li::before { content: '→'; content: '→' / ''; margin-inline-end: .4em; }
  .tag { font-size: .75rem; font-weight: 650; letter-spacing: .06em; text-transform: uppercase;
    color: var(--muted-foreground, inherit); }
  .guidance, .job .control-status, [data-controls-refresh] { margin-top: .5rem; }
  .alert .control-status { color: inherit; font-weight: 600; }
  .control-actions, .control-confirm-actions { display: flex; flex-wrap: wrap; align-items: center; gap: .65rem; }
  .control-actions .danger { border-color: var(--destructive, #c33); }
  .control-confirm { margin-top: .8rem; padding-top: .8rem; border-top: var(--line); }
  .control-confirm > p { margin-bottom: .65rem; }
  .stop-confirm { display: flex; flex-wrap: wrap; align-items: center; gap: .5rem; margin-bottom: .65rem; }
  .stop-confirm input { box-sizing: border-box; min-width: 0; max-width: 100%; min-height: 2.4rem; font: inherit;
    color: inherit; background: var(--card, Canvas); border: 1px solid var(--input, #888); border-radius: .5rem;
    padding: .4rem .6rem; }
  .columns { display: grid; grid-template-columns: minmax(15rem, 2fr) minmax(0, 3fr); gap: 1rem; align-items: start; }
  .lib { overflow: hidden; }
  .tools, .detail { padding: 1rem; }
  .summary { flex-wrap: wrap; }
  .summary .badge { margin-inline-start: auto; }
  .summary span:not(.badge), .list label span, .preview p { color: var(--muted-foreground, inherit);
    font-size: .875rem; }
  .filters { flex-wrap: wrap; gap: .45rem; margin-top: .75rem; }
  .filters input { flex: 1 1 9rem; }
  .filters select { flex: 1 1 auto; }
  .upload { padding: 0 1rem .8rem; }
  .dropzone { box-sizing: border-box; position: relative; width: 100%; min-width: 0; min-height: 3.5rem; display: grid;
    grid-template-columns: minmax(0, 1fr); place-items: center; align-content: center; gap: .1rem; text-align: center;
    border: 2px dashed var(--input, #888); border-radius: .6rem; padding: .5rem .75rem; }
  .dropzone span, .dropzone strong { pointer-events: none; }
  .dropzone span, .upload-note, .upload-result { color: var(--muted-foreground, inherit); font-size: .8rem; }
  .dropzone input { position: absolute; inset: 0; z-index: 1; width: 100%; height: 100%; opacity: 0; cursor: pointer; }
  .dropzone:has(:focus-visible), .dropzone.dragging { outline: 2px solid var(--ring, #4e81f8); outline-offset: 2px; }
  .dropzone.dragging { background: var(--accent, #8882); }
  .upload-note, .upload-result { margin-top: .45rem; }
  .upload-result { font-size: .875rem; }
  .upload-confirm, .upload-progress { margin-top: .6rem; }
  .upload-actions, .upload-progress { display: flex; flex-wrap: wrap; align-items: center; gap: .65rem; }
  .upload-actions { margin-top: .5rem; }
  .upload-progress p { flex: 1 1 100%; }
  .upload-progress progress { flex: 1 1 8rem; min-width: 0; }
  .list { max-height: clamp(15rem, 58dvh, 38rem); overflow: auto; border-top: var(--line); }
  .list label { display: grid; grid-template-columns: auto minmax(0, 1fr) auto; gap: .7rem; align-items: center;
    padding: .85rem 1rem; position: relative; }
  .list label + label { border-top: var(--line); }
  .list label:hover { background: var(--accent, #8882); }
  .list label input { position: absolute; width: 1px; height: 1px; opacity: 0; }
  .list label:has(:focus-visible) { outline-offset: -3px; }
  .list label bdi { min-width: 0; white-space: pre-wrap; overflow-wrap: anywhere; }
  .list label span { font-variant-numeric: tabular-nums; white-space: nowrap; }
  .list label.current { background: var(--selected, #4e81f82b); color: var(--selected-foreground, inherit);
    box-shadow: inset .2rem 0 var(--control-on, #4e81f8); font-weight: 600; }
  .list label.current span { color: inherit; }
  .detail-head { display: flex; flex-wrap: wrap; justify-content: space-between; gap: .5rem;
    color: var(--muted-foreground, inherit); }
  .detail h2 { white-space: pre-wrap; margin-top: .25rem; font-size: 1.1rem; }
  .back { display: none; margin-bottom: .8rem; }
  .notice { display: grid; place-items: center; align-content: center; text-align: center; padding: 1.5rem 1rem;
    min-height: 8rem; gap: .9rem; }
  .notice p { max-width: 48ch; }
  .placeholder { min-height: 14rem; color: var(--muted-foreground, inherit); margin: 0; }
  .preview { position: relative; display: grid; grid-template-columns: minmax(0, 1fr); justify-items: center;
    align-content: center; text-align: center; gap: .75rem; min-height: 12rem; margin-top: .8rem;
    padding: 1rem; box-sizing: border-box; background: var(--surface, #8881); border: var(--line);
    border-radius: .6rem; }
  .preview p { max-width: 34ch; text-wrap: pretty; }
  .preview img { width: 100%; max-height: 42dvh; object-fit: contain; }
  .stamp { justify-self: start; padding: .15rem .45rem; border-radius: .35rem; font-size: .75rem;
    background: var(--card, Canvas); color: var(--muted-foreground, inherit); }
  .held { margin-top: .8rem; color: var(--destructive-text, inherit); font-weight: 600; font-size: .875rem; }
  .note { margin-top: .8rem; color: var(--muted-foreground, inherit); font-size: .875rem; }
  @container (width <= 650px) {
    .columns { grid-template-columns: minmax(0, 1fr); }
    .columns[data-picked=yes] .lib, .columns[data-picked=no] .detail { display: none; }
    .back { display: inline-flex; }
    .list { max-height: none; }
    .preview { min-height: 9rem; }
    .preview img { max-height: 30dvh; }
    .tools, .detail, .list label { padding: .75rem; }
    .upload { padding: 0 .75rem .75rem; }
    .alert, .camera, .controls-panel, .job.last { padding: .6rem .75rem; }
    .filters input { font-size: 1rem; }
    .job img { width: 4.5rem; height: 4.5rem; }
    canvas { max-height: 35dvh; }
  }
</style>
