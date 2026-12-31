<script>
  import { onMount } from 'svelte';
  import { cameraEnabled, cameraSupport, playCamera, resolveNativeCamera } from './camera.js';

  let { host, camera } = $props();
  let canvas = $state();
  let phase = $state('starting');
  let message = $state('nativeCameraStarting');

  const verifyEvery = 10_000;
  const lookupTimeout = 10_000;
  const messages = new Set([
    'cameraTrust', 'cameraUnsupported', 'cameraInsecure', 'cameraForbidden', 'cameraExpired', 'cameraBusy',
    'cameraOffline', 'cameraFailed', 'cameraTimeout', 'cameraDecode', 'nativeCameraStarting',
    'nativeCameraUnavailable', 'nativeCameraForbidden', 'nativeCameraChanged', 'nativeCameraTimeout',
    'nativeCameraStopped',
  ]);
  const wait = (milliseconds, signal) => {
    let timer;
    let abort;
    const result = new Promise((resolve, reject) => {
      timer = setTimeout(resolve, milliseconds);
      abort = () => {
        clearTimeout(timer);
        reject(new DOMException('Cancelled', 'AbortError'));
      };
      if (signal.aborted) abort();
      else signal.addEventListener('abort', abort, { once: true });
    });
    return result.finally(() => signal.removeEventListener('abort', abort));
  };

  function clear() {
    if (canvas) canvas.width = canvas.height = 0;
  }

  function coded(code) {
    const error = new Error(code);
    error.code = code;
    return error;
  }

  function code(error) {
    if (error?.name === 'AbortError') return undefined;
    return messages.has(error?.code) ? error.code : 'nativeCameraUnavailable';
  }

  async function list(signal) {
    const deadline = new AbortController();
    const stop = AbortSignal.any([signal, host.signal, deadline.signal]);
    const timer = setTimeout(() => deadline.abort(), lookupTimeout);
    try {
      const answer = await host.client.listCameras({}, stop);
      stop.throwIfAborted();
      return resolveNativeCamera(camera, host.namespace, answer);
    } catch (error) {
      if (signal.aborted || host.signal.aborted) throw new DOMException('Cancelled', 'AbortError');
      if (deadline.signal.aborted) throw coded('nativeCameraTimeout');
      if (error?.name === 'AbortError') throw coded('nativeCameraStopped');
      if ([401, 403, 404].includes(error?.status ?? error?.problem?.status)) throw coded('nativeCameraForbidden');
      if ([408, 504].includes(error?.status ?? error?.problem?.status)) throw coded('nativeCameraTimeout');
      if (error?.code === 'nativeCameraUnavailable') throw error;
      throw coded('nativeCameraUnavailable');
    } finally {
      clearTimeout(timer);
      deadline.abort();
    }
  }

  function same(a, b) {
    return a.name === b.name && a.type === b.type && a.serving === b.serving && a.device_id === b.device_id;
  }

  async function monitor(record, signal, stop, fail) {
    for (;;) {
      await wait(verifyEvery, signal);
      const current = await list(signal);
      if (!same(record, current)) {
        const changed = coded('nativeCameraChanged');
        fail.current = changed;
        stop.abort(changed);
        throw changed;
      }
    }
  }

  onMount(() => {
    const stop = new AbortController();
    const failure = { current: undefined };
    let settled = false;
    const stopped = () => {
      if (settled) return;
      stop.abort();
      clear();
      phase = 'failed';
      message = 'nativeCameraStopped';
    };
    const hidden = () => {
      if (document.hidden) stopped();
    };
    const leave = stopped;
    document.addEventListener('visibilitychange', hidden);
    globalThis.addEventListener?.('pagehide', leave);
    globalThis.addEventListener?.('offline', leave);

    const run = async () => {
      if (globalThis.document?.hidden) throw coded('nativeCameraStopped');
      const support = cameraSupport();
      if (support) {
        const error = new Error(support);
        error.code = support;
        throw error;
      }
      const record = await list(stop.signal);
      stop.signal.throwIfAborted();
      if (!await cameraEnabled(host, record.device_id, stop.signal, camera)) {
        const disabled = new Error('nativeCameraUnavailable');
        disabled.code = 'nativeCameraUnavailable';
        throw disabled;
      }
      stop.signal.throwIfAborted();
      phase = 'starting';
      message = 'nativeCameraStarting';
      const stream = playCamera(host, record.device_id, canvas, stop.signal, shown => {
        if (stop.signal.aborted) return;
        phase = shown ? 'playing' : 'starting';
        message = shown ? '' : 'nativeCameraStarting';
      }, camera);
      await Promise.all([stream, monitor(record, stop.signal, stop, failure)]);
    };

    run().catch(error => {
      if (settled) return;
      if (error?.name === 'AbortError' && stop.signal.aborted) {
        if (!failure.current) return;
        error = failure.current;
      }
      const next = code(error) ?? 'nativeCameraStopped';
      stop.abort();
      clear();
      phase = 'failed';
      message = next;
    });

    return () => {
      settled = true;
      stop.abort();
      document.removeEventListener('visibilitychange', hidden);
      globalThis.removeEventListener?.('pagehide', leave);
      globalThis.removeEventListener?.('offline', leave);
      clear();
    };
  });
</script>

<div class="native-camera" data-part="panda-connect-live">
  <canvas bind:this={canvas} aria-label={host.t('cameraAlt')} width="0" height="0"></canvas>
  {#if phase !== 'playing'}
    <p role="status">{host.t(message)}</p>
  {/if}
</div>

<style>
  .native-camera {
    position: relative;
    display: grid;
    place-items: center;
    width: 100%;
    height: 100%;
    min-height: 8rem;
    overflow: hidden;
    background: #000;
  }
  canvas {
    display: block;
    width: 100%;
    height: 100%;
    object-fit: contain;
  }
  p {
    position: absolute;
    inset: 0;
    display: grid;
    place-items: center;
    margin: 0;
    padding: 1rem;
    color: #fff;
    text-align: center;
    text-wrap: pretty;
  }
</style>
