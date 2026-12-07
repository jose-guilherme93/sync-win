import { cleanup, fireEvent, render, screen, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import ReleaseNotes from './ReleaseNotes.svelte'

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' }
  })
}

const NOTES = {
  version: '0.19.0',
  releases: [
    {
      version: '0.19.0',
      date: '2026-12-07',
      sections: [
        { title: 'Features', items: ['server: serve the newest release notes', 'web: add the What\'s new screen'] },
        { title: 'Bug Fixes', items: ['agent: keep the tunnel open across a restart'] }
      ]
    },
    {
      version: '0.18.0',
      date: '2026-11-16',
      sections: [
        { title: 'Features', items: ['web: show the agent cost per machine'] }
      ]
    }
  ]
}

function stubFetch(handler: (url: string, init?: RequestInit) => Response | Promise<Response>) {
  const calls: { url: string; init?: RequestInit }[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      calls.push({ url, init })
      return handler(url, init)
    })
  )
  return { calls }
}

describe('What\'s new screen', () => {
  afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
  })

  it('renders the current version and both releases with their items', async () => {
    const { calls } = stubFetch(() => json(NOTES))
    render(ReleaseNotes, { props: { authHeaders: { Authorization: 'Bearer test-token' } } })

    expect(await screen.findByRole('heading', { name: '0.19.0' })).toBeTruthy()
    expect(screen.getByRole('heading', { name: '0.18.0' })).toBeTruthy()
    // The header repeats the running version; the release block carries it too.
    expect(screen.getAllByText('0.19.0')).toHaveLength(2)
    expect(screen.getByText('2026-12-07')).toBeTruthy()
    expect(screen.getByText('2026-11-16')).toBeTruthy()
    expect(screen.getAllByText('Features')).toHaveLength(2)
    expect(screen.getByText('Bug Fixes')).toBeTruthy()
    expect(screen.getByText('web: add the What\'s new screen')).toBeTruthy()
    expect(screen.getByText('web: show the agent cost per machine')).toBeTruthy()

    expect(calls).toHaveLength(1)
    expect(calls[0].url).toBe('/api/release-notes')
    // apiFetch normalises the headers, so read them the way the request will.
    expect(new Headers(calls[0].init?.headers).get('Authorization')).toBe('Bearer test-token')
  })

  it('marks the newest release apart from the previous one without colour', async () => {
    stubFetch(() => json(NOTES))
    render(ReleaseNotes)

    const newest = (await screen.findByRole('heading', { name: '0.19.0' })).closest('article') as HTMLElement
    const previous = screen.getByRole('heading', { name: '0.18.0' }).closest('article') as HTMLElement
    expect(newest.classList.contains('latest')).toBe(true)
    expect(previous.classList.contains('latest')).toBe(false)
  })

  it('says the notes are not available when the server returns none', async () => {
    stubFetch(() => json({ version: '0.19.0', releases: [] }))
    render(ReleaseNotes)

    expect(await screen.findByText('Release notes are not available in this build')).toBeTruthy()
    expect(screen.getByText('0.19.0')).toBeTruthy()
  })

  it('reports a failed request and loads the notes on retry', async () => {
    let attempt = 0
    stubFetch(() => {
      attempt += 1
      return attempt === 1 ? json({ error: 'unavailable' }, 500) : json(NOTES)
    })
    render(ReleaseNotes)

    expect(await screen.findByText('Could not load release notes')).toBeTruthy()
    expect(screen.getByText('request failed (500)')).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))

    expect(await screen.findByRole('heading', { name: '0.19.0' })).toBeTruthy()
    expect(screen.getByText('web: add the What\'s new screen')).toBeTruthy()
    expect(screen.queryByText('Could not load release notes')).toBeNull()
  })
})
