<script>
  import { onMount } from 'svelte';
  import { addJobsBatch, clearJobs, getEvents, getMeta, getSettings, listJobs, listSeries, postAction, postGroupAction, summarizeSeriesIssues, testTelegramSettings, updateSettings } from '#lib/api.js';
  import { notifyFinishedJobs } from '#lib/notifications.js';
  import { displayStatus } from '#lib/status.js';
  import { errMsg } from '#lib/errors.js';
  import { humanBytes, humanDuration, localTimeZone } from '#lib/format.js';
  import { countsFor, detectSite, parseUrls, sortJobs } from '#lib/job-utils.js';
  import JobsTable from '#lib/components/JobsTable.svelte';
  import AddJobsModal from '#lib/components/AddJobsModal.svelte';
  import LogsModal from '#lib/components/LogsModal.svelte';
  import ConfirmModal from '#lib/components/ConfirmModal.svelte';
  import RetryExtractModal from '#lib/components/RetryExtractModal.svelte';
  import SettingsModal from '#lib/components/SettingsModal.svelte';
  import FolderBrowser from '#lib/components/FolderBrowser.svelte';
  import SeriesSection from '#lib/components/SeriesSection.svelte';

  const statusOptions = ['', 'queued', 'resolving', 'downloading', 'paused', 'decrypting', 'completed', 'failed', 'decrypt_failed', 'deleted'];
  const outDirFavoritesStorageKey = 'dlq.outDirFavorites';
  const seriesAttentionPollMs = 60_000;

  const DEFAULT_OUT_DIR_PLACEHOLDER = 'Select a preset or type a path';

  let jobs = [];
  let jobsLoaded = false;
  let pollError = '';
  let actionError = '';
  let refreshInFlight = 0;
  let refreshSeq = 0;

  let statusFilter = '';
  let includeDeleted = false;
  let autoRefresh = true;
  let refreshInterval = 3;
  let timer = null;
  let showAdd = false;
  let sortKey = 'id';
  let sortDir = 'desc';
  let confirmOpen = false;
  let retryTarget = null;
  let retryPassword = '';
  let retryBusy = false;
  let retryError = '';
  let confirmOptions = { title: '', message: '', confirmLabel: 'Confirm' };
  // Set for confirms that run their own async work (clear); otherwise confirm resolves the request.
  let confirmRun = null;
  let confirmResolve = null;
  let confirmBusy = false;
  let confirmError = '';
  let activeTab = 'queue';
  let watcherModalOpen = false;

  let addOutDir = '';
  let addUrlsText = '';
  let addArchivePassword = '';
  let addResults = [];
  let addErrors = [];
  let adding = false;
  let addError = '';
  let addProgress = null;
  let outDirPresets = [];
  let outDirFavorites = [];
  let metaError = '';
  let metaVersion = '';

  let showLogs = false;
  let logsJob = null;

  let showSettings = false;
  let settingsConcurrency = 2;
  let settingsMaxAttempts = 5;
  let settingsAutoDecrypt = true;
  let settingsError = '';
  let settingsSaving = false;
  let settingsLoading = false;
  let settingsLoadError = '';
  let settingsLoaded = false;

  let settingsTelegramEnabled = false;
  let settingsTelegramBotToken = '';
  let settingsTelegramBotTokenSet = false;
  let settingsTelegramChatId = '';
  let settingsTelegramEvents = { completed: true, failed: true, retrying: false, extract_failed: true };
  // Same text as the fallbacks in internal/notify/render.go.
  const DEFAULT_COMPLETED_TEMPLATE = '✅ {name} ({size}) finished in {duration}';
  const DEFAULT_FAILURE_TEMPLATE = '❌ {name}: {event} - {error}';

  let settingsTelegramCompletedTemplate = DEFAULT_COMPLETED_TEMPLATE;
  let settingsTelegramFailureTemplate = DEFAULT_FAILURE_TEMPLATE;
  let settingsTelegramTesting = false;
  let settingsTelegramTestResult = '';
  let settingsTelegramTestError = '';

  let showBrowser = false;
  let bodyLockState = null;

  let seriesWatches = [];
  let seriesPollTimer = null;

  $: counts = countsFor(jobs);
  $: activeCount = counts.queued + counts.resolving + counts.downloading + counts.paused + counts.decrypting;
  $: failedCount = counts.failed + counts.decrypt_failed;
  $: totalSpeed = jobs.reduce((sum, job) => {
    if (job.status !== 'downloading') return sum;
    return sum + (job.download_speed ?? 0);
  }, 0);
  $: totalSpeedLabel = totalSpeed > 0 ? `${humanBytes(totalSpeed)}/s` : '—';
  $: inProgressJobs = jobs.filter((job) => (
    job.status === 'queued' ||
    job.status === 'resolving' ||
    job.status === 'downloading' ||
    job.status === 'paused' ||
    job.status === 'decrypting'
  ));
  $: inProgressBytesRemaining = inProgressJobs.reduce((sum, job) => {
    const total = job.size_bytes ?? 0;
    if (total <= 0) return sum;
    const done = Math.max(0, Math.min(total, job.bytes_done ?? 0));
    return sum + Math.max(0, total - done);
  }, 0);
  $: inProgressKnownSizeCount = inProgressJobs.reduce((sum, job) => {
    const total = job.size_bytes ?? 0;
    return total > 0 ? sum + 1 : sum;
  }, 0);
  $: overallEtaSeconds = totalSpeed > 0 && inProgressBytesRemaining > 0
    ? Math.ceil(inProgressBytesRemaining / totalSpeed)
    : 0;
  $: overallEtaLabel = overallEtaSeconds > 0
    ? `${inProgressKnownSizeCount < inProgressJobs.length ? '≥ ' : ''}${humanDuration(overallEtaSeconds)}`
    : '—';
  $: overallEtaHint = inProgressJobs.length > 0 && inProgressKnownSizeCount < inProgressJobs.length
    ? `${inProgressKnownSizeCount}/${inProgressJobs.length} sized`
    : '';
  $: seriesIssueSummary = summarizeSeriesIssues(seriesWatches);

  // Timer ticks skip while a request is in flight; explicit refreshes always run.
  // Only the newest request may apply its response.
  async function refresh({ fromTimer = false } = {}) {
    if (fromTimer && refreshInFlight > 0) {
      return;
    }

    refreshSeq += 1;
    const seq = refreshSeq;
    refreshInFlight += 1;
    try {
      const include = includeDeleted || statusFilter === 'deleted';
      const next = await listJobs(statusFilter || undefined, include);
      if (seq !== refreshSeq) {
        return;
      }

      jobs = next;
      pollError = '';
      jobsLoaded = true;
      notifyFinishedJobs(jobs);
    } catch (err) {
      if (seq !== refreshSeq) {
        return;
      }

      pollError = errMsg(err);
      jobsLoaded = true;
    } finally {
      refreshInFlight -= 1;
    }
  }

  async function refreshSeriesAttention() {
    // The automations tab keeps seriesWatches current through onWatchesChanged.
    if (activeTab === 'automations') {
      return;
    }

    try {
      seriesWatches = await listSeries();
    } catch {
      // Series API may be unconfigured; keep the last known count rather than erroring the page.
    }
  }

  function stopSeriesPoll() {
    if (seriesPollTimer) {
      clearInterval(seriesPollTimer);
      seriesPollTimer = null;
    }
  }

  function startSeriesPoll() {
    stopSeriesPoll();
    seriesPollTimer = setInterval(refreshSeriesAttention, seriesAttentionPollMs);
  }

  function stopTimer() {
    if (timer) {
      clearInterval(timer);
      timer = null;
    }
  }

  function startTimer() {
    stopTimer();
    if (!autoRefresh || activeTab !== 'queue') return;
    const intervalMs = Math.max(1, Number(refreshInterval) || 1) * 1000;
    timer = setInterval(() => refresh({ fromTimer: true }), intervalMs);
  }

  function toggleSort(key) {
    if (sortKey === key) {
      sortDir = sortDir === 'asc' ? 'desc' : 'asc';
    } else {
      sortKey = key;
      sortDir = 'asc';
    }
  }

  function sortIndicator(key) {
    if (sortKey !== key) return '';
    return sortDir === 'asc' ? ' ↑' : ' ↓';
  }

  function setSort(key) {
    if (sortKey === key) return;
    sortKey = key;
    sortDir = 'asc';
  }

  function toggleSortDirection() {
    sortDir = sortDir === 'asc' ? 'desc' : 'asc';
  }

  async function handleAdd() {
    addError = '';
    addResults = [];
    const urls = parseUrls(addUrlsText);
    const outDir = (addOutDir ?? '').trim();
    if (!outDir) {
      addError = 'Download folder is required.';
      return;
    }
    if (urls.length === 0) {
      addError = 'Add at least one URL.';
      return;
    }
    adding = true;
    addProgress = { done: 0, total: urls.length };
    try {
      addResults = await addJobsBatch({
        urls,
        out_dir: outDir,
        archive_password: addArchivePassword || undefined
      }, (url) => detectSite(url) || undefined, (done, total) => {
        addProgress = { done, total };
      });
    } finally {
      adding = false;
      addProgress = null;
    }

    await refresh();
    const failed = addResults.filter((r) => !r.ok);
    if (failed.length > 0) {
      // Keep only the failed URLs so a retry does not re-add the ones that worked.
      addUrlsText = failed.map((r) => r.url).join('\n');
      return;
    }

    addUrlsText = '';
    addArchivePassword = '';
    addResults = [];
    showAdd = false;
  }

  async function handleAction(id, action) {
    try {
      await postAction(id, action);
      await refresh();
    } catch (err) {
      actionError = errMsg(err);
    }
  }

  async function handleGroupAction(groupId, action) {
    try {
      await postGroupAction(groupId, action);
      await refresh();
    } catch (err) {
      actionError = errMsg(err);
    }
  }

  function openRetryExtract(target) {
    retryTarget = target;
    retryPassword = '';
    retryError = '';
  }

  function resetRetryExtract() {
    retryTarget = null;
    retryPassword = '';
    retryError = '';
  }

  // Closing mid-request would let its result land in the next opened dialog.
  function closeRetryExtract() {
    if (retryBusy) {
      return;
    }
    resetRetryExtract();
  }

  async function submitRetryExtract() {
    if (!retryTarget || retryBusy) {
      return;
    }
    retryBusy = true;
    retryError = '';
    const body = retryPassword.trim() ? { archive_password: retryPassword } : undefined;
    try {
      if (retryTarget.groupId) {
        await postGroupAction(retryTarget.groupId, 'retry-decrypt', body);
      } else {
        await postAction(retryTarget.jobId, 'retry', body);
      }
      resetRetryExtract();
      await refresh();
    } catch (err) {
      retryError = errMsg(err);
    } finally {
      retryBusy = false;
    }
  }

  function settleConfirm(result) {
    const resolve = confirmResolve;
    confirmResolve = null;
    confirmRun = null;
    confirmOpen = false;
    resolve?.(result);
  }

  function openConfirm(options, run = null) {
    // A new request supersedes a pending one.
    confirmResolve?.(false);
    confirmResolve = null;
    confirmOptions = options;
    confirmRun = run;
    confirmBusy = false;
    confirmError = '';
    confirmOpen = true;
  }

  // Closing mid-run would let the run's settle resolve the next request.
  function closeConfirm() {
    if (confirmBusy) {
      return;
    }
    settleConfirm(false);
  }

  function requestConfirm(options) {
    return new Promise((resolve) => {
      openConfirm(options);
      confirmResolve = resolve;
    });
  }

  async function runClear() {
    await clearJobs();
    await refresh();
  }

  function requestClear() {
    openConfirm({
      title: 'Clear completed jobs',
      message: 'Completed jobs are hidden from the list. Show them again with Include deleted.',
      confirmLabel: 'Clear'
    }, runClear);
  }

  async function handleConfirm() {
    if (!confirmRun) {
      settleConfirm(true);
      return;
    }

    const run = confirmRun;
    confirmBusy = true;
    confirmError = '';
    try {
      await run();
      settleConfirm(true);
    } catch (err) {
      confirmError = errMsg(err);
    } finally {
      confirmBusy = false;
    }
  }

  async function handleFiles(event) {
    const input = event.currentTarget;
    if (!input.files || input.files.length === 0) return;
    const texts = [];
    for (const file of input.files) {
      texts.push(await file.text());
    }
    const appended = texts.join('\n');
    addUrlsText = addUrlsText ? `${addUrlsText}\n${appended}` : appended;
    input.value = '';
  }

  async function loadMeta() {
    metaError = '';
    try {
      const meta = await getMeta();
      outDirPresets = Array.isArray(meta.out_dir_presets) ? meta.out_dir_presets : [];
      metaVersion = typeof meta.version === 'string' ? meta.version : '';
    } catch (err) {
      metaError = errMsg(err);
      outDirPresets = [];
      metaVersion = '';
    }
  }

  function openLogs(job) {
    logsJob = job;
    showLogs = true;
  }

  function applyTelegramSettings(telegram) {
    if (!telegram) {
      return;
    }

    settingsTelegramEnabled = telegram.enabled;
    settingsTelegramBotTokenSet = telegram.bot_token_set;
    settingsTelegramChatId = telegram.chat_id;
    settingsTelegramEvents = { ...telegram.events };
    settingsTelegramCompletedTemplate = telegram.completed_template || DEFAULT_COMPLETED_TEMPLATE;
    settingsTelegramFailureTemplate = telegram.failure_template || DEFAULT_FAILURE_TEMPLATE;
    settingsTelegramBotToken = '';
  }

  async function loadSettings() {
    settingsError = '';
    settingsLoadError = '';
    settingsTelegramTestResult = '';
    settingsTelegramTestError = '';
    settingsLoaded = false;
    settingsLoading = true;
    try {
      const settings = await getSettings();
      settingsConcurrency = settings.concurrency;
      settingsMaxAttempts = settings.max_attempts;
      settingsAutoDecrypt = settings.auto_decrypt;
      applyTelegramSettings(settings.telegram);
      settingsLoaded = true;
    } catch (err) {
      settingsLoadError = errMsg(err);
    } finally {
      settingsLoading = false;
    }
  }

  async function saveSettings() {
    // Saving defaults over a failed load would overwrite real settings.
    if (!settingsLoaded) {
      return;
    }

    settingsError = '';
    settingsSaving = true;
    try {
      const updated = await updateSettings({
        concurrency: settingsConcurrency,
        max_attempts: settingsMaxAttempts,
        auto_decrypt: settingsAutoDecrypt,
        telegram: {
          enabled: settingsTelegramEnabled,
          chat_id: settingsTelegramChatId,
          events: settingsTelegramEvents,
          completed_template: settingsTelegramCompletedTemplate,
          failure_template: settingsTelegramFailureTemplate,
          ...(settingsTelegramBotToken ? { bot_token: settingsTelegramBotToken } : {})
        }
      });
      settingsConcurrency = updated.concurrency;
      settingsMaxAttempts = updated.max_attempts;
      settingsAutoDecrypt = updated.auto_decrypt;
      applyTelegramSettings(updated.telegram);
      showSettings = false;
    } catch (err) {
      settingsError = errMsg(err);
    } finally {
      settingsSaving = false;
    }
  }

  async function testTelegram() {
    settingsTelegramTestResult = '';
    settingsTelegramTestError = '';
    settingsTelegramTesting = true;
    try {
      const payload = {
        chat_id: settingsTelegramChatId,
        completed_template: settingsTelegramCompletedTemplate,
        ...(settingsTelegramBotToken ? { bot_token: settingsTelegramBotToken } : {})
      };
      await testTelegramSettings(payload);
      settingsTelegramTestResult = 'Test message sent.';
    } catch (err) {
      settingsTelegramTestError = errMsg(err);
    } finally {
      settingsTelegramTesting = false;
    }
  }

  function openSettings() {
    showSettings = true;
    loadSettings();
  }

  function normalizeOutDirPath(path) {
    const trimmed = String(path ?? '').trim();
    if (!trimmed || trimmed === '/') return trimmed;
    return trimmed.replace(/\/+$/, '');
  }

  function loadOutDirFavorites() {
    if (typeof localStorage === 'undefined') return;
    try {
      const stored = JSON.parse(localStorage.getItem(outDirFavoritesStorageKey) || '[]');
      outDirFavorites = Array.isArray(stored)
        ? [...new Set(stored.map(normalizeOutDirPath).filter(Boolean))]
        : [];
    } catch {
      outDirFavorites = [];
    }
  }

  function saveOutDirFavorites() {
    if (typeof localStorage === 'undefined') return;
    localStorage.setItem(outDirFavoritesStorageKey, JSON.stringify(outDirFavorites));
  }

  function addOutDirFavorite(path) {
    const favorite = normalizeOutDirPath(path);
    if (!favorite || outDirFavorites.includes(favorite)) return;
    outDirFavorites = [favorite, ...outDirFavorites].slice(0, 20);
    saveOutDirFavorites();
  }

  function removeOutDirFavorite(path) {
    const favorite = normalizeOutDirPath(path);
    outDirFavorites = outDirFavorites.filter((item) => item !== favorite);
    saveOutDirFavorites();
  }

  function openBrowser() {
    showBrowser = true;
  }

  function selectBrowserPath(path) {
    addOutDir = path;
    showBrowser = false;
  }

  function tabFromURL() {
    if (typeof window === 'undefined') return 'queue';
    return new URL(window.location.href).searchParams.get('tab') === 'automations' ? 'automations' : 'queue';
  }

  function writeTabToURL(tab, replace = false) {
    if (typeof window === 'undefined') return;
    const url = new URL(window.location.href);
    url.searchParams.set('tab', tab);
    window.history[replace ? 'replaceState' : 'pushState']({}, '', url);
  }

  function selectTab(tab, focus = false, updateURL = true) {
    if (tab !== 'queue' && tab !== 'automations') return;
    // Keep the tab controls locked while a watcher dialog is open, but still
    // honour browser back/forward navigation. The popstate handler passes
    // updateURL=false, so navigation cannot be stranded behind a modal.
    if (watcherModalOpen && tab !== activeTab && updateURL) return;
    const changed = activeTab !== tab;
    activeTab = tab;
    if (updateURL && changed) writeTabToURL(tab);
    if (tab === 'queue') refresh();
    if (focus && typeof document !== 'undefined') {
      requestAnimationFrame(() => document.getElementById(`${tab}-tab`)?.focus());
    }
  }

  function handleTabKey(event) {
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
    event.preventDefault();
    selectTab(activeTab === 'queue' ? 'automations' : 'queue', true);
  }

  function syncBodyScrollLock(isOpen) {
    if (typeof document === 'undefined') return;
    const body = document.body;
    if (isOpen && !bodyLockState) {
      bodyLockState = {
        overflow: body.style.overflow,
        paddingRight: body.style.paddingRight
      };
      const scrollbarWidth = window.innerWidth - document.documentElement.clientWidth;
      const hasStableScrollbarGutter = typeof CSS !== 'undefined' && CSS.supports?.('scrollbar-gutter: stable');
      body.style.overflow = 'hidden';
      if (!hasStableScrollbarGutter && scrollbarWidth > 0) body.style.paddingRight = `${scrollbarWidth}px`;
    } else if (!isOpen && bodyLockState) {
      body.style.overflow = bodyLockState.overflow;
      body.style.paddingRight = bodyLockState.paddingRight;
      bodyLockState = null;
    }
  }

  $: {
    autoRefresh;
    refreshInterval;
    activeTab;
    startTimer();
  }

  $: parsedUrls = parseUrls(addUrlsText);
  $: sortedJobs = sortJobs(jobs, sortKey, sortDir);
  $: addErrors = addResults.filter((result) => !result.ok);

  $: logsCurrentJob = logsJob ? (jobs.find((job) => job.id === logsJob.id) ?? logsJob) : null;
  $: logsSubtitle = logsCurrentJob ? `Job #${logsCurrentJob.id} · ${displayStatus(logsCurrentJob)} · ${localTimeZone()}` : '';

  $: pageModalOpen = showAdd || showBrowser || showLogs || showSettings || confirmOpen || retryTarget !== null || watcherModalOpen;
  $: syncBodyScrollLock(pageModalOpen);

  onMount(() => {
    activeTab = tabFromURL();
    writeTabToURL(activeTab, true);
    const handlePopState = () => selectTab(tabFromURL(), false, false);
    window.addEventListener('popstate', handlePopState);
    refresh();
    loadMeta();
    loadOutDirFavorites();
    refreshSeriesAttention();
    startSeriesPoll();
    return () => {
      stopTimer();
      stopSeriesPoll();
      window.removeEventListener('popstate', handlePopState);
      syncBodyScrollLock(false);
    };
  });
</script>

<main class="page">
  <header class="header">
    <div class="header-main">
      <div class="brand">
        <div class="brand-title">
          <h1>DLQ Control Deck</h1>
          {#if metaVersion}
            <span class="badge badge-version">{metaVersion}</span>
          {/if}
        </div>
      </div>
      <div class="app-tabs" role="tablist" aria-label="DLQ sections">
        <button class:active={activeTab === 'queue'} role="tab" aria-selected={activeTab === 'queue'} aria-controls="queue-panel" id="queue-tab" tabindex={activeTab === 'queue' ? 0 : -1} type="button" disabled={watcherModalOpen} on:click={() => selectTab('queue')} on:keydown={handleTabKey}>Queue</button>
        <button class:active={activeTab === 'automations'} role="tab" aria-selected={activeTab === 'automations'} aria-controls="automations-panel" id="automations-tab" tabindex={activeTab === 'automations' ? 0 : -1} type="button" disabled={watcherModalOpen} on:click={() => selectTab('automations')} on:keydown={handleTabKey}>
          Automations
          {#if seriesIssueSummary.action > 0}
            <span class="count-badge" aria-label={`${seriesIssueSummary.action} series need action`}>{seriesIssueSummary.action}</span>
          {:else if seriesIssueSummary.notFound > 0}
            <span class="count-badge muted" aria-label={`${seriesIssueSummary.notFound} series ${seriesIssueSummary.notFound === 1 ? 'has' : 'have'} episodes not found`}>{seriesIssueSummary.notFound}</span>
          {/if}
        </button>
      </div>
      {#if pollError}
        <span class="badge badge-error" role="alert" title={pollError}>Error: {pollError}</span>
      {/if}
    </div>
    <div class="toolbar">
      <button class="btn ghost" on:click={openSettings}>Settings</button>
    </div>
  </header>

  {#if actionError}
    <div class="alert error page-alert" role="alert">
      <span>{actionError}</span>
      <button class="btn tiny ghost" type="button" on:click={() => (actionError = '')}>Dismiss</button>
    </div>
  {/if}

  <div id="queue-panel" role="tabpanel" aria-labelledby="queue-tab" hidden={activeTab !== 'queue'}>
      <div class="stats">
        <div class="stat stat-total"><span>Total Jobs</span><strong>{jobs.length}</strong></div>
        <div class="stat stat-active"><span>Active</span><strong>{activeCount}</strong></div>
        <div class="stat stat-success"><span>Completed</span><strong>{counts.completed}</strong></div>
        <div class="stat stat-failed"><span>Failed</span><strong>{failedCount}</strong></div>
        <div class="stat stat-speed"><span>Total Speed</span><strong>{totalSpeedLabel}</strong></div>
        <div class="stat stat-eta"><span>Overall ETA</span><strong>{overallEtaLabel}</strong>{#if overallEtaHint}<small>{overallEtaHint}</small>{/if}</div>
      </div>
      <JobsTable
        {jobs}
        loaded={jobsLoaded}
        {requestConfirm}
        {sortedJobs}
        {statusOptions}
        {sortKey}
        {sortDir}
        bind:statusFilter
        bind:includeDeleted
        bind:autoRefresh
        bind:refreshInterval
        {sortIndicator}
        onRefresh={() => refresh()}
        onToggleSort={toggleSort}
        onSetSort={setSort}
        onToggleSortDirection={toggleSortDirection}
        onRequestClear={requestClear}
        onOpenLogs={openLogs}
        onJobAction={handleAction}
        onGroupAction={handleGroupAction}
        onRetryExtract={openRetryExtract}
      />
  </div>
  <div id="automations-panel" role="tabpanel" aria-labelledby="automations-tab" hidden={activeTab !== 'automations'}>
    {#if activeTab === 'automations'}
      <SeriesSection {outDirPresets} {outDirFavorites} onAddFavorite={addOutDirFavorite} onRemoveFavorite={removeOutDirFavorite} onModalOpenChange={(open) => (watcherModalOpen = open)} onChanged={() => refresh()} onWatchesChanged={(watches) => (seriesWatches = watches)} {requestConfirm} />
    {/if}
  </div>
</main>

{#if activeTab === 'queue'}
  <button class="fab" on:click={() => (showAdd = true)} aria-label="Add jobs">
    <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M11 5h2v14h-2zM5 11h14v2H5z" /></svg>
  </button>
{/if}

<AddJobsModal
  show={showAdd}
  bind:addOutDir
  bind:addUrlsText
  bind:addArchivePassword
  outDirPlaceholder={DEFAULT_OUT_DIR_PLACEHOLDER}
  {outDirPresets}
  {outDirFavorites}
  parsedUrlCount={parsedUrls.length}
  {adding}
  {addProgress}
  {addError}
  {metaError}
  {addErrors}
  onClose={() => (showAdd = false)}
  onOpenBrowser={openBrowser}
  onRemoveFavorite={removeOutDirFavorite}
  onHandleFiles={handleFiles}
  onClearUrls={() => (addUrlsText = '')}
  onSubmit={handleAdd}
/>

<LogsModal
  show={showLogs}
  title="Job events"
  subtitle={logsSubtitle}
  load={(limit) => getEvents(logsJob.id, limit)}
  onClose={() => (showLogs = false)}
/>

<ConfirmModal
  show={confirmOpen}
  title={confirmOptions.title}
  message={confirmOptions.message}
  confirmLabel={confirmOptions.confirmLabel}
  busy={confirmBusy}
  error={confirmError}
  onConfirm={handleConfirm}
  onClose={closeConfirm}
/>

<RetryExtractModal
  show={retryTarget !== null}
  bind:password={retryPassword}
  busy={retryBusy}
  error={retryError}
  onSubmit={submitRetryExtract}
  onClose={closeRetryExtract}
/>

<SettingsModal
  show={showSettings}
  bind:settingsConcurrency
  bind:settingsMaxAttempts
  bind:settingsAutoDecrypt
  bind:settingsTelegramEnabled
  bind:settingsTelegramBotToken
  bind:settingsTelegramChatId
  bind:settingsTelegramEvents
  bind:settingsTelegramCompletedTemplate
  bind:settingsTelegramFailureTemplate
  {settingsTelegramBotTokenSet}
  {settingsTelegramTesting}
  {settingsTelegramTestResult}
  {settingsTelegramTestError}
  {settingsLoading}
  {settingsLoadError}
  onRetryLoad={loadSettings}
  {settingsError}
  {settingsSaving}
  onClose={() => (showSettings = false)}
  onSave={saveSettings}
  onTestTelegram={testTelegram}
/>

<FolderBrowser
  bind:show={showBrowser}
  favoritePaths={outDirFavorites}
  onSelect={selectBrowserPath}
  onAddFavorite={addOutDirFavorite}
  onRemoveFavorite={removeOutDirFavorite}
/>
