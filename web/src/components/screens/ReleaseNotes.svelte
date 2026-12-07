<script lang="ts">
  import { onMount } from 'svelte'
  import { apiFetch, apiURL } from '../../lib/api'
  import EmptyState from '../ui/EmptyState.svelte'
  import Skeleton from '../ui/Skeleton.svelte'

  // The release notes are read-only: one request on mount, no polling. The
  // endpoint serves what release-please already wrote into CHANGELOG.md, so the
  // screen never owns a second copy of the notes.
  export let authHeaders: Record<string, string> = {}

  type NotesSection = { title: string; items: string[] }
  type Release = { version: string; date: string; sections: NotesSection[] }

  let version = ''
  let releases: Release[] = []
  let loading = true
  let loaded = false
  let error = ''

  // A malformed payload must not blank the screen: every field is optional in
  // practice, and a missing release list is the same state as a build without
  // notes.
  function readNotes(payload: unknown): { version: string; releases: Release[] } {
    const data = (payload ?? {}) as Record<string, unknown>
    const rows = Array.isArray(data.releases) ? data.releases : []
    return {
      version: typeof data.version === 'string' ? data.version : '',
      releases: rows.flatMap((entry) => {
        const row = (entry ?? {}) as Record<string, unknown>
        if (typeof row.version !== 'string' || !row.version) return []
        const rawSections = Array.isArray(row.sections) ? row.sections : []
        return [{
          version: row.version,
          date: typeof row.date === 'string' ? row.date : '',
          sections: rawSections.flatMap((entry) => {
            const block = (entry ?? {}) as Record<string, unknown>
            const items = Array.isArray(block.items)
              ? block.items.filter((item): item is string => typeof item === 'string')
              : []
            if (items.length === 0) return []
            return [{ title: typeof block.title === 'string' ? block.title : '', items }]
          })
        }]
      })
    }
  }

  async function load() {
    loading = true
    error = ''
    try {
      const res = await apiFetch(apiURL('/api/release-notes'), { headers: authHeaders })
      if (!res.ok) throw new Error(`request failed (${res.status})`)
      const notes = readNotes(await res.json())
      version = notes.version
      releases = notes.releases
      loaded = true
    } catch (e) {
      error = e instanceof Error ? e.message : 'Could not load the release notes'
    } finally {
      loading = false
    }
  }

  onMount(() => {
    void load()
  })
</script>

<section class="release-notes">
  <header class="page-head">
    <div>
      <p class="eyebrow">Server</p>
      <h1>What's new</h1>
    </div>
    <div class="running">
      <span class="k">Server version</span>
      <span class="running-version mono">{version || '—'}</span>
    </div>
  </header>

  {#if loading && !loaded}
    <Skeleton variant="list" rows={3} />
  {:else if error}
    <EmptyState
      icon="alert"
      title="Could not load release notes"
      message={error}
      actionLabel="Retry"
      onAction={load}
    />
  {:else if releases.length === 0}
    <EmptyState
      icon="file"
      title="Release notes are not available in this build"
    />
  {:else}
    <div class="releases">
      {#each releases as release, index (release.version)}
        <!-- The newest release is heavier and carries a rule; the previous one
             is ordinary weight, so the two are told apart without colour. -->
        <article class="release" class:latest={index === 0}>
          <header class="release-head">
            <h2 class="version mono">{release.version}</h2>
            {#if release.date}<span class="date">{release.date}</span>{/if}
          </header>
          {#each release.sections as section, sectionIndex (sectionIndex)}
            <div class="group">
              <h3 class="group-title">{section.title}</h3>
              <ul class="items">
                {#each section.items as item}<li>{item}</li>{/each}
              </ul>
            </div>
          {/each}
        </article>
      {/each}
    </div>
  {/if}
</section>

<style>
  .release-notes {
    display: grid;
    gap: 1rem;
    max-width: 900px;
  }

  .page-head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 1rem;
  }

  .page-head h1 {
    margin: 0.1rem 0 0;
    font-size: 1.25rem;
    color: var(--text-bright);
  }

  .eyebrow {
    margin: 0;
    color: var(--text-faint);
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.09em;
    text-transform: uppercase;
  }

  .running {
    display: grid;
    justify-items: end;
    gap: 0.1rem;
    flex-shrink: 0;
  }

  .k {
    color: var(--text-faint);
    font-size: 9px;
    font-weight: 700;
    letter-spacing: 0.08em;
    text-transform: uppercase;
  }

  .running-version {
    color: var(--text-bright);
    font-size: 1.45rem;
    font-weight: 600;
    line-height: 1.1;
    font-variant-numeric: tabular-nums;
  }

  .releases {
    display: grid;
    gap: 0.6rem;
  }

  .release {
    display: grid;
    gap: 0.75rem;
    padding: 0.9rem 1rem;
    background: var(--card);
    border: 1px solid var(--border);
    border-left: 1px solid var(--border);
    border-radius: var(--radius-sm);
  }

  .release.latest {
    border-left: 3px solid var(--border-strong);
    padding-left: 0.95rem;
  }

  .release-head {
    display: flex;
    align-items: baseline;
    gap: 0.6rem;
  }

  .version {
    margin: 0;
    color: var(--text);
    font-size: 1rem;
    font-weight: 500;
  }

  .latest .version {
    color: var(--text-bright);
    font-size: 1.3rem;
    font-weight: 700;
  }

  .date {
    color: var(--text-faint);
    font-size: 0.72rem;
    font-variant-numeric: tabular-nums;
  }

  .group {
    display: grid;
    gap: 0.3rem;
  }

  .group-title {
    margin: 0;
    color: var(--text-faint);
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.08em;
    text-transform: uppercase;
  }

  .items {
    display: grid;
    gap: 0.25rem;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .items li {
    position: relative;
    padding-left: 0.9rem;
    color: var(--text);
    font-size: 0.84rem;
    line-height: 1.5;
    overflow-wrap: anywhere;
  }

  .items li::before {
    content: '';
    position: absolute;
    left: 0.1rem;
    top: 0.62em;
    width: 4px;
    height: 4px;
    border-radius: 50%;
    background: var(--text-faint);
  }

  .mono {
    font-family: var(--mono);
    font-variant-numeric: tabular-nums;
  }

  @media (max-width: 560px) {
    .page-head {
      flex-direction: column;
    }

    .running {
      justify-items: start;
    }
  }
</style>
