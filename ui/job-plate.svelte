<script>
  // The reviewed plate picture of one print: a cell of the Jobs listing, or a section on the print's page. It draws
  // nothing at all without a picture, which keeps the host's card hidden.
  let { host, plates, jobId, detail = false } = $props();
  const t = (key) => host.t(key);
  let picture = $state.raw(null);
  // Never another job's picture, not even until the effect below has run.
  const url = $derived(picture?.jobId === jobId ? picture.url : '');

  $effect(() => {
    const id = jobId;
    return plates.watch(id, (next) => { picture = { jobId: id, url: next }; });
  });
</script>

{#if url}
  {#if detail}
    <figure>
      <img data-panda-plate="detail" src={url} alt={t('jobPlate')} onerror={() => { picture = null; }}>
      <figcaption>{t('jobPlateCaption')}</figcaption>
    </figure>
  {:else}
    <img data-panda-plate="column" src={url} alt={t('jobPlate')} title={t('jobPlateCaption')}
      onerror={() => { picture = null; }}>
  {/if}
{/if}

<style>
  img { display: block; object-fit: contain; max-width: 100%; }
  img[data-panda-plate='column'] { display: inline-block; width: 2.5rem; height: 2.5rem; vertical-align: middle; }
  img[data-panda-plate='detail'] { width: auto; height: auto; max-height: 120px; max-width: min(120px, 100%); }
  figure { margin: 0; }
  figcaption { margin-top: 0.25rem; font-size: 0.75rem; opacity: 0.75; }
</style>
