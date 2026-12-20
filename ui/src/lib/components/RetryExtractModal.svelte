<script>
  import Modal from './Modal.svelte';

  export let show = false;
  export let password = '';
  export let busy = false;
  export let error = '';
  export let onSubmit = () => {};
  export let onClose = () => {};
</script>

<Modal {show} title="Retry extraction" className="modal-narrow" {onClose}>
  <form id="retry-extract-form" on:submit|preventDefault={onSubmit}>
    <label for="retry-archive-password">Archive password</label>
    <input
      id="retry-archive-password"
      type="password"
      autocomplete="off"
      data-initial-focus
      bind:value={password}
    />
    <p class="notice">Leave empty to keep the current password</p>
    {#if error}
      <p class="alert error" role="alert">{error}</p>
    {/if}
  </form>
  <svelte:fragment slot="footer">
    <div class="actions">
      <button class="btn" type="submit" form="retry-extract-form" disabled={busy}>
        {busy ? 'Retry…' : 'Retry'}
      </button>
      <button class="btn ghost" type="button" on:click={onClose}>Cancel</button>
    </div>
  </svelte:fragment>
</Modal>
