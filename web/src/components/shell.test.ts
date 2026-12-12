import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'
import { createMemoryHistory } from 'vue-router'
import App from '../App.vue'
import { createAppRouter } from '../router'
import { download, FakeEventSource, list, Reply, source, stubApi } from '../testing/api'
import { useDownloads } from '../stores/downloads'
import { useInbox } from '../stores/inbox'
import { useMemory } from '../stores/memory'
import { useSources } from '../stores/sources'
import { useStatus } from '../stores/status'
import { useSettings } from '../stores/settings'
import { useTheme } from '../stores/theme'

const scan = { enabled: true, ok: true, message: '', address: 'x', latency_ms: 3, scanning: false, count: 0, last_scan: '' }

function routes(over: Record<string, unknown> = {}) {
  return {
    '/api/downloads': list([]),
    '/api/sources': [source('qobuz', 'Qobuz')],
    '/api/library/scan': scan,
    '/api/telegram': { enabled: false, connected: false, username: '', users: 0 },
    ...over,
  }
}

beforeEach(() => {
  localStorage.clear()
  FakeEventSource.all = []
  vi.stubGlobal('EventSource', FakeEventSource)
})
afterEach(() => vi.unstubAllGlobals())

async function mountAt(path: string) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const router = createAppRouter(createMemoryHistory())
  await router.push(path)
  const wrapper = mount(App, { global: { plugins: [pinia, router] } })
  await flushPromises()
  return { wrapper, router }
}

const tab = (w: Awaited<ReturnType<typeof mountAt>>['wrapper'], name: string) => w.findAll('nav a').find((a) => a.text().startsWith(name))!

test('/ opens the Library and unknown paths too, and Library is the first tab', async () => {
  stubApi(routes({
    '/api/library/index': { indexing: false, ready: true, albums: 0, tracks: 0, read: 0, error: '' },
    '/api/library/filters': { albums: 0, issues: 0, no_mbid: 0, kinds: [], folders: [], sources: [], no_source: 0, types: [] },
    '/api/library/albums': { albums: [], total: 0, limit: 100, offset: 0 },
  }))
  const { wrapper, router } = await mountAt('/')
  expect(router.currentRoute.value.path).toBe('/library')
  expect(wrapper.findAll('nav a').map((a) => a.text())[0]).toMatch(/^Library/)
  expect(wrapper.find('a.brand').attributes('href')).toBe('/')
  expect((await mountAt('/nowhere')).router.currentRoute.value.path).toBe('/library')
})

test('the Downloads lamp lights only while a download runs or waits', async () => {
  stubApi(routes())
  const { wrapper } = await mountAt('/search')
  expect(tab(wrapper, 'Downloads').find('.led').exists()).toBe(false)
  useDownloads().items[1] = download(1, { status: 'running' })
  await flushPromises()
  expect(tab(wrapper, 'Downloads').find('.led').exists()).toBe(true)
  useDownloads().items[1] = download(1, { status: 'queued' })
  await flushPromises()
  expect(tab(wrapper, 'Downloads').find('.led').exists()).toBe(true)
  useDownloads().items[1] = download(1, { status: 'failed' })
  await flushPromises()
  expect(tab(wrapper, 'Downloads').find('.led').exists()).toBe(false)
})

test('a tab never shows a number', async () => {
  stubApi(routes({ '/api/downloads': list([download(1), download(2)]) }))
  const { wrapper } = await mountAt('/search')
  expect(tab(wrapper, 'Downloads').text()).not.toMatch(/\d/)
})

test('the Status lamp lights only while a part needs attention', async () => {
  stubApi(routes())
  const { wrapper } = await mountAt('/search')
  expect(tab(wrapper, 'Status').find('.led').exists()).toBe(false)

  const sources = useSources()
  sources.list[0]!.health = { ok: false, message: 'Qobuz token expired' }
  await flushPromises()
  expect(tab(wrapper, 'Status').find('.led').attributes('title')).toBe('Qobuz token expired')

  sources.list[0]!.health = { ok: true }
  useStatus().scan = { ...scan, ok: false }
  await flushPromises()
  expect(tab(wrapper, 'Status').find('.led').attributes('title')).toBe("Navidrome doesn't answer")

  useStatus().scan = scan
  await flushPromises()
  expect(tab(wrapper, 'Status').find('.led').exists()).toBe(false)
})

test('a source that was never set up needs no attention while another is ready', async () => {
  stubApi(routes({ '/api/sources': [source('qobuz', 'Qobuz'), source('applemusic', 'Apple Music', { enabled: false, health: { ok: false } })] }))
  const { wrapper } = await mountAt('/search')
  expect(tab(wrapper, 'Status').find('.led').exists()).toBe(false)
})

test('with no source ready, Status asks for attention', async () => {
  stubApi(routes({ '/api/sources': [source('qobuz', 'Qobuz', { enabled: false, health: { ok: false } })] }))
  const { wrapper } = await mountAt('/search')
  expect(tab(wrapper, 'Status').find('.led').attributes('title')).toBe('No source is ready')
})

test('Night is the default and the switch is remembered', async () => {
  stubApi(routes())
  const { wrapper } = await mountAt('/search')
  expect(wrapper.find('.rs').classes()).not.toContain('day')
  await wrapper.find('button[aria-label="Switch to Day"]').trigger('click')
  expect(wrapper.find('.rs').classes()).toContain('day')
  await flushPromises()
  expect(localStorage.getItem('shelf.theme')).toBe('day')
  setActivePinia(createPinia())
  expect(useTheme().day).toBe(true)
})

const phoneWindow = () =>
  vi.stubGlobal('matchMedia', () => ({ matches: true, addEventListener() {}, removeEventListener() {} }))

test('Compact sets the root class on the desktop, and Status offers the switch', async () => {
  stubApi(routes())
  localStorage.setItem('shelf.density', 'compact')
  const { wrapper } = await mountAt('/status')
  expect(wrapper.find('.rs').classes()).toContain('compact')
  expect(wrapper.find('[aria-label="Density"]').exists()).toBe(true)
  useSettings().density = 'comfortable'
  await flushPromises()
  expect(wrapper.find('.rs').classes()).not.toContain('compact')
})

test('the phone ignores the density and offers no switch', async () => {
  stubApi(routes())
  phoneWindow()
  localStorage.setItem('shelf.density', 'compact')
  const { wrapper } = await mountAt('/status')
  expect(wrapper.find('.rs').classes()).not.toContain('compact')
  expect(wrapper.find('[aria-label="Density"]').exists()).toBe(false)
})

test('the phone Status has the Account, Passkeys and Password units before Theme, and Shelf last', async () => {
  stubApi(routes({ '/api/auth': { provider: 'simple', account: { id: 1, username: 'alice' }, setup_needed: false }, '/api/auth/passkeys': { passkeys: [] } }))
  phoneWindow()
  const { wrapper } = await mountAt('/status')
  const labels = wrapper.findAll('section.smod').map((s) => s.attributes('aria-label'))
  expect(labels.slice(-5)).toEqual(['Account', 'Passkeys', 'Password', 'Theme', 'Shelf'])
  expect(wrapper.find('button[aria-label="Sign out of Shelf"]').exists()).toBe(true)
})

const libraryOnlyRoutes = {
  '/api/library/scan': scan,
  '/api/library/index': { indexing: false, ready: true, albums: 0, tracks: 0, read: 0, error: '' },
  '/api/library/filters': { albums: 0, issues: 0, no_mbid: 0, kinds: [], folders: [], sources: [], no_source: 0, types: [] },
  '/api/library/albums': { albums: [], total: 0, limit: 100, offset: 0 },
  '/api/library/musicbrainz': { ok: true, message: '', latency_ms: 5, checked_at: '' },
}

test('with downloads disabled, Search and Downloads hide and redirect to Library', async () => {
  stubApi(libraryOnlyRoutes)
  const { wrapper, router } = await mountAt('/library')
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Status'])
  expect(tab(wrapper, 'Status').find('.led').exists()).toBe(false)

  await router.push('/downloads')
  await flushPromises()
  expect(router.currentRoute.value.path).toBe('/library')

  await router.push('/search?q=blue')
  await flushPromises()
  expect(router.currentRoute.value.path).toBe('/library')
})

test('with downloads disabled, Status hides sources, Telegram and Notices and skips their calls', async () => {
  const calls = stubApi(libraryOnlyRoutes)
  const { wrapper } = await mountAt('/status')
  const labels = wrapper.findAll('section.unit, section.smod').map((s) => s.attributes('aria-label'))
  expect(labels).toContain('Navidrome')
  expect(labels).toContain('Library')
  expect(labels).not.toContain('Qobuz')
  expect(labels).not.toContain('Apple Music')
  expect(labels).not.toContain('Telegram')
  expect(labels).not.toContain('Notices')
  expect(calls.some((c) => c.url.startsWith('/api/sources'))).toBe(false)
  expect(calls.some((c) => c.url.startsWith('/api/telegram'))).toBe(false)
  expect(calls.some((c) => c.url.startsWith('/api/applemusic/wrapper'))).toBe(false)
})

test('transient failure on /api/downloads keeps Downloads page on a retry view instead of redirecting', async () => {
  stubApi({ ...libraryOnlyRoutes, '/api/downloads': new Reply(500, { error: 'Database is busy' }), '/api/sources': new Reply(500, { error: 'Database is busy' }) })
  const { wrapper, router } = await mountAt('/downloads')
  expect(router.currentRoute.value.path).toBe('/downloads')
  expect(wrapper.text()).toContain('Database is busy')
  expect(wrapper.findAll('button').some((b) => b.text() === 'Retry')).toBe(true)
})

test('Status Check again retries download detection after a transient startup failure', async () => {
  stubApi({ ...libraryOnlyRoutes, '/api/downloads': new Reply(503, { error: 'Starting up' }), '/api/sources': new Reply(503, { error: 'Starting up' }) })
  const { wrapper, router } = await mountAt('/library')
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Status'])
  expect(useDownloads().enabled).toBe(null)

  await router.push('/status')
  await flushPromises()
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Status'])

  stubApi(routes(libraryOnlyRoutes))
  await wrapper.findAll('button').find((b) => b.text() === 'Check again')!.trigger('click')
  await flushPromises()
  expect(useDownloads().enabled).toBe(true)
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Search', 'Downloads', 'Status'])
  expect(wrapper.findAll('section.unit, section.smod').map((s) => s.attributes('aria-label'))).toContain('Qobuz')
})

test('direct load of Downloads deduplicates detection while the probe is deferred', async () => {
  let resolveProbe!: (v: unknown) => void
  const calls = stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/downloads?status=queued': () =>
      new Promise((resolve) => {
        resolveProbe = resolve
      }),
  })
  const pinia = createPinia()
  setActivePinia(pinia)
  const router = createAppRouter(createMemoryHistory())
  await router.push('/downloads')
  const wrapper = mount(App, { global: { plugins: [pinia, router] } })
  await flushPromises()
  expect(useDownloads().detecting).toBe(true)
  expect(calls.filter((c) => c.url.startsWith('/api/downloads?status=queued'))).toHaveLength(1)

  resolveProbe(list([download(1, { status: 'running', title: 'Live' })]))
  await flushPromises()
  expect(useDownloads().enabled).toBe(true)
  expect(useDownloads().detecting).toBe(false)
  expect(wrapper.text()).toContain('Live')
})

test('reconnect 503 after downloads were off recovers on Status Check again', async () => {
  stubApi(libraryOnlyRoutes)
  const { wrapper } = await mountAt('/status')
  const stream = FakeEventSource.all.at(-1)!
  stream.onopen?.()
  expect(useDownloads().enabled).toBe(false)
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Status'])

  // Server restarts with downloads enabled, but first reconnect probe hits 503.
  stubApi({ ...libraryOnlyRoutes, '/api/downloads': new Reply(503, { error: 'Starting up' }) })
  stream.onerror?.()
  stream.onopen?.()
  await flushPromises()
  expect(useDownloads().enabled).toBe(false)
  expect(useDownloads().detectError).toBe('Starting up')

  // Check again retries detection and restores Search, Downloads, and Status cards.
  stubApi(routes(libraryOnlyRoutes))
  await wrapper.findAll('button').find((b) => b.text() === 'Check again')!.trigger('click')
  await flushPromises()
  expect(useDownloads().enabled).toBe(true)
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Search', 'Downloads', 'Status'])
  expect(wrapper.findAll('section.unit, section.smod').map((s) => s.attributes('aria-label'))).toContain('Qobuz')
})

test('Status Check again disables downloads UI when /api/sources answers 404', async () => {
  stubApi(routes(libraryOnlyRoutes))
  const { wrapper } = await mountAt('/status')
  expect(useDownloads().enabled).toBe(true)
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Search', 'Downloads', 'Status'])

  stubApi(libraryOnlyRoutes)
  await wrapper.findAll('button').find((b) => b.text() === 'Check again')!.trigger('click')
  await flushPromises()
  expect(useDownloads().enabled).toBe(false)
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Status'])
  const labels = wrapper.findAll('section.unit, section.smod').map((s) => s.attributes('aria-label'))
  expect(labels).not.toContain('Qobuz')
  expect(labels).not.toContain('Telegram')
  expect(labels).not.toContain('Notices')
})

test('Search still runs when active downloads answer 200 and history answers 500', async () => {
  const calls = stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/downloads?status=queued': list([]),
    '/api/downloads?status=done': new Reply(500, { error: 'history broken' }),
    '/api/downloads?status=failed': list([]),
    '/api/search': { items: [{ ref: { source: 'qobuz', kind: 'album', id: 'a1' }, title: 'Blue', artist: 'Joni', quality: {} }], total: 1, limit: 20, offset: 0 },
  })
  const { wrapper, router } = await mountAt('/search?q=blue')
  expect(router.currentRoute.value.path).toBe('/search')
  expect(useDownloads().enabled).toBe(true)
  expect(calls.some((c) => c.url.startsWith('/api/search'))).toBe(true)
  expect(wrapper.text()).toContain('Blue')
})

test('Downloads page shows active album and history error with Retry when history answers 500', async () => {
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/downloads?status=queued': list([download(1, { status: 'running', title: 'Live Album' })]),
    '/api/downloads?status=done': new Reply(500, { error: 'history broken' }),
    '/api/downloads?status=failed': list([]),
  })
  const { wrapper } = await mountAt('/downloads')
  expect(wrapper.text()).toContain('Live Album')
  expect(wrapper.text()).not.toContain('Nothing downloading')
  expect(wrapper.text()).toContain('history broken')

  stubApi(routes({ ...libraryOnlyRoutes, '/api/downloads': list([download(2, { status: 'done', title: 'Finished Album' })]) }))
  await wrapper.find('.dl-load-err button').trigger('click')
  await flushPromises()
  expect(wrapper.find('.dl-load-err').exists()).toBe(false)
  expect(wrapper.text()).toContain('Finished Album')
})

test('stale /api/sources 404 from an earlier Status check cannot disable a recovered session', async () => {
  let resolveOldSources!: (v: unknown) => void
  let hangNext = false
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/sources': () => {
      if (hangNext) {
        hangNext = false
        return new Promise((r) => {
          resolveOldSources = r
        })
      }
      return [source('qobuz', 'Qobuz')]
    },
  })
  const { wrapper } = await mountAt('/status')
  const stream = FakeEventSource.all.at(-1)!
  stream.onopen?.()
  expect(useDownloads().enabled).toBe(true)

  // Start an older Status check whose /api/sources call hangs.
  hangNext = true
  const oldCheck = useStatus().check()
  await flushPromises()
  expect(hangNext).toBe(false)

  // Reconnect completes first with healthy downloads and sources.
  stream.onerror?.()
  stream.onopen?.()
  await flushPromises()
  expect(useDownloads().enabled).toBe(true)
  expect(useSources().list).toHaveLength(1)

  // Now the stale /api/sources call finishes with 404; it must not disable the recovered session.
  resolveOldSources(new Reply(404, { error: 'Not Found' }))
  await oldCheck
  await flushPromises()
  expect(useDownloads().enabled).toBe(true)
  expect(useSources().list).toHaveLength(1)
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Search', 'Downloads', 'Status'])
})

test('stale /api/sources 200 from an earlier Status check cannot overwrite recovered sources or trigger stale wrapper reads', async () => {
  let resolveOldSources!: (v: unknown) => void
  let hangNext = false
  const calls = stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/sources': () => {
      if (hangNext) {
        hangNext = false
        return new Promise((r) => {
          resolveOldSources = r
        })
      }
      return [source('qobuz', 'Qobuz', { health: { ok: true, message: 'Fresh' } })]
    },
    '/api/applemusic/wrapper': { state: 'running', storefront: 'us', since: '', error: '', code_deadline: null },
  })
  await mountAt('/status')
  const stream = FakeEventSource.all.at(-1)!
  stream.onopen?.()

  hangNext = true
  const oldCheck = useStatus().check()
  await flushPromises()

  // Reconnect completes with fresh Qobuz-only sources.
  stream.onerror?.()
  stream.onopen?.()
  await flushPromises()
  expect(useSources().list.map((s) => s.id)).toEqual(['qobuz'])

  // Stale /api/sources 200 arrives with Apple Music enabled; it must not overwrite sources or fetch the wrapper.
  resolveOldSources([source('applemusic', 'Apple Music', { enabled: true })])
  await oldCheck
  await flushPromises()
  expect(useSources().list.map((s) => s.id)).toEqual(['qobuz'])
  expect(calls.some((c) => c.url.startsWith('/api/applemusic/wrapper'))).toBe(false)
})

test('an older overlapping Status check getting 404 on /api/sources cannot disable downloads after a newer check succeeded', async () => {
  let resolveOldSources!: (v: unknown) => void
  let hangNext = false
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/sources': () => {
      if (hangNext) {
        hangNext = false
        return new Promise((r) => {
          resolveOldSources = r
        })
      }
      return [source('qobuz', 'Qobuz')]
    },
  })
  const { wrapper } = await mountAt('/status')
  expect(useDownloads().enabled).toBe(true)

  // Two overlapping Check again runs share the same downloads generation.
  hangNext = true
  const firstCheck = useStatus().check()
  await flushPromises()
  await useStatus().check()
  expect(useDownloads().enabled).toBe(true)
  expect(useSources().list).toHaveLength(1)

  resolveOldSources(new Reply(404, { error: 'Not Found' }))
  await firstCheck
  await flushPromises()
  expect(useDownloads().enabled).toBe(true)
  expect(useSources().list).toHaveLength(1)
  expect(wrapper.findAll('nav a').map((a) => a.text())).toEqual(['Library', 'Search', 'Downloads', 'Status'])
})

test('stale Telegram 404 and wrapper 503 cannot overwrite a newer Status check', async () => {
  let resolveOldTg!: (v: unknown) => void
  let resolveOldWrap!: (v: unknown) => void
  let hangNext = false
  const okTg = { enabled: true, connected: true, username: 'shelfbot', users: 1 }
  const okWrap = { state: 'running', storefront: 'us', since: '', error: '', code_deadline: null }
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/sources': [source('applemusic', 'Apple Music', { enabled: true })],
    '/api/telegram': () =>
      hangNext
        ? new Promise((r) => {
            resolveOldTg = r
          })
        : okTg,
    '/api/applemusic/wrapper': () =>
      hangNext
        ? new Promise((r) => {
            resolveOldWrap = r
          })
        : okWrap,
  })
  await mountAt('/status')

  hangNext = true
  const oldCheck = useStatus().check()
  await flushPromises()
  hangNext = false
  await useStatus().check()
  expect(useStatus().telegram).toEqual(okTg)
  expect(useStatus().wrapper).toEqual(okWrap)
  expect(useStatus().wrapperAnswers).toBe(true)

  resolveOldTg(new Reply(404, { error: 'Not Found' }))
  resolveOldWrap(new Reply(503, { error: 'down' }))
  await oldCheck
  await flushPromises()
  expect(useStatus().telegram).toEqual(okTg)
  expect(useStatus().wrapper).toEqual(okWrap)
  expect(useStatus().wrapperAnswers).toBe(true)
})

test('DownloadPanel keeps showing a refreshed download when a stale initial loadDetail rejects', async () => {
  let resolveInitial!: (v: unknown) => void
  let detailCalls = 0
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/downloads': list([download(9, { status: 'done', title: 'Refreshed Album' })]),
    '/api/downloads/9': () => {
      detailCalls++
      if (detailCalls === 1) {
        return new Promise((r) => {
          resolveInitial = r
        })
      }
      return { ...download(9, { status: 'done', title: 'Refreshed Album' }), tracks: [], children: [], provenance_path: '' }
    },
  })
  const { wrapper } = await mountAt('/downloads/9')
  const stream = FakeEventSource.all.at(-1)!
  stream.onopen?.()

  // Reconnect refreshes open detail 9 cleanly before the initial request rejects.
  stream.onerror?.()
  stream.onopen?.()
  await flushPromises()
  expect(wrapper.text()).toContain('Refreshed Album')

  resolveInitial(new Reply(404, { error: 'stale not found' }))
  await flushPromises()
  expect(wrapper.text()).toContain('Refreshed Album')
  expect(wrapper.text()).not.toContain('stale not found')
})

test('DownloadPanel shows the reconnect refresh 503 error instead of staying on Loading when both requests fail', async () => {
  let resolveInitial!: (v: unknown) => void
  let detailCalls = 0
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/downloads': list([download(9, { status: 'running', title: 'Pending Album' })]),
    '/api/downloads/9': () => {
      detailCalls++
      if (detailCalls === 1) {
        return new Promise((r) => {
          resolveInitial = r
        })
      }
      return new Reply(503, { error: 'temporarily unavailable' })
    },
  })
  const { wrapper, router } = await mountAt('/downloads')
  const stream = FakeEventSource.all.at(-1)!
  stream.onopen?.()

  await router.push('/downloads/9')
  await flushPromises()
  expect(wrapper.text()).toContain('Loading')

  // Reconnect refresh returns 503 with no cached detail, then initial request also fails.
  stream.onerror?.()
  stream.onopen?.()
  await flushPromises()
  resolveInitial(new Reply(500, { error: 'stale error' }))
  await flushPromises()
  expect(wrapper.text()).toContain('temporarily unavailable')
  expect(wrapper.text()).not.toContain('Loading')
})

test('DownloadPanel and HistoryList show Incomplete clearly for upcoming albums with unavailable tracks', async () => {
  const upcoming = download(36, {
    source: 'applemusic',
    title: 'Grand Theft Auto VI: Original Score',
    artist: 'Justice',
    status: 'partial',
    tracks_total: 50,
    tracks_done: 5,
    tracks_failed: 0,
    tracks_unavailable: 45,
    folder: 'apple-music/Justice - Grand Theft Auto VI_ Original Score (2026)[16B-44.1kHz]',
  })
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/sources': [
      source('applemusic', 'Apple Music', {
        formats: [{ id: 'applemusic:alac', label: 'ALAC', description: 'Apple Music ALAC', default: true }],
      }),
    ],
    '/api/downloads?status=queued,running': list([]),
    '/api/downloads?status=done,': list([upcoming]),
    '/api/downloads?status=failed': list([]),
    '/api/downloads/36': {
      ...upcoming,
      provenance_path: `${upcoming.folder}/shelf.txt`,
      children: [],
      tracks: [
        { position: 1, disc: 1, item_id: '1', title: 'Starting From Zero', artist: 'Justice', status: 'done', path: `${upcoming.folder}/01. Starting From Zero.flac`, codec: 'flac', bit_depth: 16, sample_rate: 44100, size: 20_000_000, error: '' },
        { position: 2, disc: 1, item_id: '2', title: 'Track 2', artist: 'Justice', status: 'unavailable', path: '', codec: '', bit_depth: 0, sample_rate: 0, size: 0, error: '' },
      ],
    },
  })
  const { wrapper } = await mountAt('/downloads/36')
  const text = wrapper.text()
  expect(text).toContain('Incomplete · 5 of 50')
  expect(text).toContain('Justice · 5 of 50 tracks · 45 unavailable')
  expect(text).toContain('45 tracks are not available on Apple Music. Retry later if more tracks become available.')
  expect(text).toContain('Unavailable')
  expect(text).not.toContain('Done with errors')
})

test('Help button and ? key work across desktop pages and Downloads/Search navigate lists with arrows and Escape', async () => {
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/downloads?status=queued,running': list([]),
    '/api/downloads?status=done,': list([download(10, { status: 'done', title: 'First' }), download(11, { status: 'done', title: 'Second' })]),
    '/api/downloads?status=failed': list([]),
    '/api/downloads/10': { ...download(10, { status: 'done', title: 'First' }), tracks: [], children: [], provenance_path: '' },
    '/api/downloads/11': { ...download(11, { status: 'done', title: 'Second' }), tracks: [], children: [], provenance_path: '' },
    '/api/search': {
      items: [
        { ref: { source: 'qobuz', kind: 'album', id: 'a1' }, title: 'Blue', artist: 'Joni', quality: {} },
        { ref: { source: 'qobuz', kind: 'album', id: 'a2' }, title: 'Hejira', artist: 'Joni', quality: {} },
      ],
      total: 2,
      limit: 20,
      offset: 0,
    },
    '/api/items/qobuz/album/a1': { ref: { source: 'qobuz', kind: 'album', id: 'a1' }, title: 'Blue', artist: 'Joni', quality: {}, tracks: [] },
    '/api/items/qobuz/album/a2': { ref: { source: 'qobuz', kind: 'album', id: 'a2' }, title: 'Hejira', artist: 'Joni', quality: {}, tracks: [] },
    '/api/inbox': { pending: 0, changes_requested: 0, connections: 1, accounts: 'none', can_create_connections: false },
    '/api/inbox/memory': { entries: [], learning: { version: 0, events_cursor: 0, history_cursor: 0, updated_at: null } },
    '/api/inbox/proposals': { proposals: [], next: null },
    '/api/inbox/connections': [],
  })
  const pinia = createPinia()
  setActivePinia(pinia)
  const router = createAppRouter(createMemoryHistory())
  await router.push('/downloads')
  const wrapper = mount(App, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await flushPromises()
  expect(wrapper.find('button[aria-label="Help"]').exists()).toBe(true)

  const press = async (key: string) => {
    document.body.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true }))
    await flushPromises()
  }

  // Pressing ? opens the Help sheet on Keyboard with Downloads shortcuts, and Escape closes it.
  await press('?')
  expect(wrapper.find('[aria-labelledby="dk-t"]').text()).toContain('Move cursor or switch download')
  await press('Escape')
  expect(wrapper.find('[aria-labelledby="dk-t"]').exists()).toBe(false)

  // ArrowDown + Enter opens first download (newest ID first); ArrowDown switches to second; Escape closes detail.
  await press('ArrowDown')
  await press('Enter')
  expect(router.currentRoute.value.path).toBe('/downloads/11')

  await press('ArrowDown')
  expect(router.currentRoute.value.path).toBe('/downloads/10')

  await press('Escape')
  expect(router.currentRoute.value.path).toBe('/downloads')

  // Search page uses the same unified arrow/Enter/Escape/slash navigation, including after clicking a row.
  await router.push('/search?q=joni')
  await flushPromises()
  const firstBtn = wrapper.get('.res-wrap .ttl-btn')
  ;(firstBtn.element as HTMLElement).focus()
  await firstBtn.trigger('click')
  await flushPromises()
  expect(router.currentRoute.value.query.open).toBe('qobuz:album:a1')
  await press('Escape')
  expect(router.currentRoute.value.query.open).toBeUndefined()
  await press('ArrowDown')
  expect(document.activeElement).not.toBe(firstBtn.element)
  await press('Enter')
  expect(router.currentRoute.value.query.open).toBe('qobuz:album:a2')
  await press('k')
  expect(router.currentRoute.value.query.open).toBe('qobuz:album:a1')
  await press('Escape')
  expect(router.currentRoute.value.query.open).toBeUndefined()

  // G opens the Tagging guide from non-Library pages; R on Status checks status again.
  await router.push('/status')
  await flushPromises()
  await press('g')
  expect(wrapper.find('[aria-labelledby="dk-t"]').text()).toContain('Tagging guide')
  await press('Escape')
  expect(wrapper.find('[aria-labelledby="dk-t"]').exists()).toBe(false)
  await press('r')
  expect(wrapper.text()).toContain('Status')

  // Memory shortcuts switch layers, open and close New rule, and return to Inbox on Escape.
  await router.push('/inbox/memory')
  await flushPromises()
  await press('2')
  expect(wrapper.get('button[role="radio"][aria-checked="true"]').text()).toContain('Preferences')
  await press('n')
  expect(wrapper.find('form[aria-label="New rule"]').exists()).toBe(true)
  await press('Escape')
  expect(wrapper.find('form[aria-label="New rule"]').exists()).toBe(false)
  await press('Escape')
  await vi.waitFor(() => expect(router.currentRoute.value.path).toBe('/inbox'))
  await flushPromises()
  wrapper.unmount()
})

test('Help modal switches between Keyboard and Tagging guide on G and ? and toggles closed on repeat', async () => {
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/inbox': { pending: 0, changes_requested: 0, connections: 1, accounts: 'none', can_create_connections: false },
    '/api/inbox/proposals': { proposals: [], next: null },
    '/api/inbox/connections': [],
  })
  const pinia = createPinia()
  setActivePinia(pinia)
  const router = createAppRouter(createMemoryHistory())
  await router.push('/status')
  const wrapper = mount(App, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await flushPromises()

  const press = async (key: string, init: KeyboardEventInit = {}) => {
    document.body.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true, ...init }))
    await flushPromises()
  }
  const activeTab = () => wrapper.get('[aria-labelledby="dk-t"] [role="radio"][aria-checked="true"]').text()

  // ? opens Keyboard, G switches to Tagging guide while Help is open, ? switches back, ? closes.
  // Held key repeats do not flicker Help open or closed.
  await press('?')
  expect(activeTab()).toBe('Keyboard')
  await press('?', { repeat: true })
  expect(activeTab()).toBe('Keyboard')
  await press('g')
  expect(activeTab()).toBe('Tagging guide')
  await press('g', { repeat: true })
  expect(activeTab()).toBe('Tagging guide')
  await press('?')
  expect(activeTab()).toBe('Keyboard')
  await press('?')
  expect(wrapper.find('[aria-labelledby="dk-t"]').exists()).toBe(false)
  await press('?', { repeat: true })
  expect(wrapper.find('[aria-labelledby="dk-t"]').exists()).toBe(false)

  // G opens Tagging guide, and G again closes it.
  await press('G', { shiftKey: true })
  expect(activeTab()).toBe('Tagging guide')
  await press('g')
  expect(wrapper.find('[aria-labelledby="dk-t"]').exists()).toBe(false)
  await press('g', { repeat: true })
  expect(wrapper.find('[aria-labelledby="dk-t"]').exists()).toBe(false)

  // Another open modal blocks G and ? from opening Help, and blocks toggling Help underneath it.
  const other = document.createElement('div')
  other.setAttribute('aria-modal', 'true')
  let shellEl: HTMLElement | null = null
  try {
    document.body.appendChild(other)
    await press('?')
    await press('g')
    expect(wrapper.find('[aria-labelledby="dk-t"]').exists()).toBe(false)
    other.remove()

    await press('?')
    expect(activeTab()).toBe('Keyboard')
    document.body.appendChild(other)
    await press('g')
    await press('?')
    expect(activeTab()).toBe('Keyboard')
    other.remove()

    // An inert ancestor also blocks Help switching underneath.
    const helpDialog = wrapper.get('[aria-labelledby="dk-t"]').element
    shellEl = helpDialog.closest('.rs') as HTMLElement
    shellEl.setAttribute('inert', '')
    await press('g')
    await press('?')
    expect(activeTab()).toBe('Keyboard')
    shellEl.removeAttribute('inert')

    await press('?')
    expect(wrapper.find('[aria-labelledby="dk-t"]').exists()).toBe(false)
  } finally {
    other.remove()
    shellEl?.removeAttribute('inert')
    wrapper.unmount()
  }
})

test('Shift+Arrow and P chords switch between enabled main pages without firing page shortcuts', async () => {
  const proposal = {
    id: 1,
    state: 'pending',
    head: 1,
    group: '',
    changes_requested: false,
    updated_at: '2026-12-09T12:00:00Z',
    album: { id: 1, current_id: 1, title: 'Blue', artist: 'Joni', folder: 'qobuz/Blue' },
    connection: { id: 1, name: 'Bot' },
    summary: { pending: 1, accepted: 0, declined: 0, superseded: 0 },
    ops: [{ id: 'g1', type: 'tag', field: 'genre', decision: 'pending' }],
  }
  const proposalDetail = {
    ...proposal,
    run_id: 1,
    follow_up_of: null,
    revisions: [{ revision: 1, author_kind: 'agent', author: 'Bot', created_at: '2026-12-09T12:00:00Z' }],
    current: {
      title: 'Fix genre',
      reason: 'Normalized',
      confidence: 90,
      uncertainties: '',
      evidence: [],
      base: [{ track_id: 1, path: 'qobuz/Blue/01.flac', revision: 'r1' }],
      ops: [{ id: 'g1', type: 'tag', field: 'genre', tracks: [{ track_id: 1, values: ['Folk'] }] }],
      preview: {
        album: { id: 1, folder: 'qobuz/Blue', title: 'Blue', artist: 'Joni' },
        files: [{ track_id: 1, path: 'qobuz/Blue/01.flac', keys: [{ key: 'GENRE', before: ['Rock'], after: ['Folk'] }], cover_before: '', cover_after: '' }],
        folder: [],
        warnings: [],
        digest: 'd1',
      },
    },
    acceptances: [],
    events: [],
  }
  stubApi({
    ...routes(libraryOnlyRoutes),
    '/api/inbox': { pending: 1, changes_requested: 0, connections: 1, accounts: 'none', can_create_connections: false },
    '/api/inbox/proposals': { proposals: [proposal], next: null },
    '/api/inbox/proposals/1': proposalDetail,
    '/api/inbox/memory': { entries: [], learning: { version: 0, events_cursor: 0, history_cursor: 0, updated_at: null } },
    '/api/inbox/connections': [],
  })
  const pinia = createPinia()
  setActivePinia(pinia)
  const router = createAppRouter(createMemoryHistory())
  await router.push('/library')
  const wrapper = mount(App, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await flushPromises()

  const press = async (key: string, init: KeyboardEventInit = {}) => {
    document.body.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true, ...init }))
    await flushPromises()
  }

  // Shift+ArrowRight steps Library -> Inbox -> Search -> Downloads -> Status -> wraps to Library.
  await press('ArrowRight', { shiftKey: true })
  expect(router.currentRoute.value.path).toBe('/inbox')
  await press('ArrowRight', { shiftKey: true })
  expect(router.currentRoute.value.path).toBe('/search')
  await press('ArrowRight', { shiftKey: true })
  expect(router.currentRoute.value.path).toBe('/downloads')
  await press('ArrowRight', { shiftKey: true })
  expect(router.currentRoute.value.path).toBe('/status')
  await press('ArrowRight', { shiftKey: true })
  expect(router.currentRoute.value.path).toBe('/library')
  await press('ArrowLeft', { shiftKey: true })
  expect(router.currentRoute.value.path).toBe('/status')

  // Plain ArrowRight does not switch pages.
  await press('ArrowRight')
  expect(router.currentRoute.value.path).toBe('/status')

  // P chords jump directly by letter or tab position, including when P repeats while held.
  await press('p')
  await press('p', { repeat: true })
  await press('i')
  expect(router.currentRoute.value.path).toBe('/inbox')

  await press('p')
  await press('m')
  expect(router.currentRoute.value.path).toBe('/inbox/memory')

  // On Memory Preferences (layer 2), P 1 jumps to Library without firing Memory's 1 shortcut.
  await press('2')
  expect(useMemory().layer).toBe('preference')
  expect(wrapper.get('button[role="radio"][aria-checked="true"]').text()).toContain('Preferences')
  await press('p')
  await press('1')
  expect(router.currentRoute.value.path).toBe('/library')
  expect(useMemory().layer).toBe('preference')

  // On an open Inbox proposal, P D jumps to Downloads without opening Inbox's Decline form.
  await router.push('/inbox/1')
  await flushPromises()
  await press('p')
  document.body.dispatchEvent(new KeyboardEvent('keydown', { key: 'd', bubbles: true, cancelable: true }))
  expect(useInbox().declining).toBe(false)
  await flushPromises()
  expect(router.currentRoute.value.path).toBe('/downloads')

  // Shift+Arrow on focused Rotary, Inbox proposal tab, and split handle switches pages without altering those controls.
  await router.push('/search')
  await flushPromises()
  const rotaryRadio = wrapper.get('[role="radiogroup"] [role="radio"][aria-checked="true"]')
  const rotaryBefore = rotaryRadio.attributes('data-opt')
  ;(rotaryRadio.element as HTMLElement).focus()
  await rotaryRadio.trigger('keydown', { key: 'ArrowRight', shiftKey: true })
  await flushPromises()
  expect(router.currentRoute.value.path).toBe('/downloads')
  await router.push('/search')
  await flushPromises()
  expect(wrapper.get('[role="radiogroup"] [role="radio"][aria-checked="true"]').attributes('data-opt')).toBe(rotaryBefore)

  await router.push('/inbox/1')
  await flushPromises()
  const fieldsTab = wrapper.get('#tab-fields')
  ;(fieldsTab.element as HTMLElement).focus()
  const tabEv = new KeyboardEvent('keydown', { key: 'ArrowRight', shiftKey: true, bubbles: true, cancelable: true })
  fieldsTab.element.dispatchEvent(tabEv)
  expect(fieldsTab.attributes('aria-selected')).toBe('true')
  await flushPromises()
  expect(router.currentRoute.value.path).toBe('/search')

  await router.push('/inbox/1')
  await flushPromises()
  const split = wrapper.get('.lib-split')
  ;(split.element as HTMLElement).focus()
  await split.trigger('keydown', { key: 'ArrowLeft', shiftKey: true })
  await flushPromises()
  expect(router.currentRoute.value.path).toBe('/library')
  expect(localStorage.getItem('inbox.list')).toBeNull()

  await press('p')
  await press('s')
  expect(router.currentRoute.value.path).toBe('/search')

  await press('p')
  await press('t')
  expect(router.currentRoute.value.path).toBe('/status')

  await press('p')
  await press('4')
  expect(router.currentRoute.value.path).toBe('/downloads')

  // P then Escape cancels the chord cleanly.
  await press('p')
  await press('Escape')
  await press('l')
  expect(router.currentRoute.value.path).toBe('/downloads')

  // Typing p inside an input does not arm the chord.
  await router.push('/search')
  await flushPromises()
  const searchInput = wrapper.get('input[type="search"]').element as HTMLInputElement
  searchInput.focus()
  searchInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'p', bubbles: true, cancelable: true }))
  searchInput.blur()
  await press('t')
  expect(router.currentRoute.value.path).toBe('/search')

  wrapper.unmount()
})

test('page switching skips disabled modules when Inbox and Downloads are off', async () => {
  stubApi(libraryOnlyRoutes)
  const pinia = createPinia()
  setActivePinia(pinia)
  const router = createAppRouter(createMemoryHistory())
  await router.push('/library')
  const wrapper = mount(App, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await flushPromises()

  const press = async (key: string, init: KeyboardEventInit = {}) => {
    document.body.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true, ...init }))
    await flushPromises()
  }

  await press('ArrowRight', { shiftKey: true })
  expect(router.currentRoute.value.path).toBe('/status')
  await press('ArrowRight', { shiftKey: true })
  expect(router.currentRoute.value.path).toBe('/library')

  // P + disabled module key consumes the key without navigating.
  await press('p')
  const ev = new KeyboardEvent('keydown', { key: 's', bubbles: true, cancelable: true })
  document.body.dispatchEvent(ev)
  await flushPromises()
  expect(ev.defaultPrevented).toBe(true)
  expect(router.currentRoute.value.path).toBe('/library')

  wrapper.unmount()
})

test('Search clears on empty input and Clear, keeps open panel on trailing space, and retries failures on Enter', async () => {
  vi.useFakeTimers()
  let wrapper: ReturnType<typeof mount> | null = null
  try {
    let failQobuz = false
    let failResolve = false
    const albumItem = { ref: { source: 'qobuz', kind: 'album', id: 'a1' }, title: 'Blue', artist: 'Joni', quality: {} }
    const calls = stubApi(routes({
      '/api/search': () => (failQobuz
        ? new Reply(503, { error: 'Qobuz: temporary failure' })
        : { items: [albumItem], total: 1, limit: 20, offset: 0 }),
      '/api/items/qobuz/album/a1': { ...albumItem, tracks: [] },
      '/api/resolve': () => (failResolve
        ? new Reply(503, { error: 'Qobuz: link lookup failed' })
        : albumItem),
    }))
    const pinia = createPinia()
    setActivePinia(pinia)
    const router = createAppRouter(createMemoryHistory())
    await router.push('/search?q=blue&open=qobuz:album:a1')
    wrapper = mount(App, { global: { plugins: [pinia, router] }, attachTo: document.body })
    await flushPromises()

    const searchCalls = () => calls.filter((c) => c.url.startsWith('/api/search?'))
    const resolveCalls = () => calls.filter((c) => c.url === '/api/resolve')
    const searchIn = wrapper.get('input[type="search"]')
    expect(wrapper.text()).toContain('Blue')
    expect(router.currentRoute.value.query.q).toBe('blue')
    expect(router.currentRoute.value.query.open).toBe('qobuz:album:a1')

    // Adding a trailing space keeps the open item panel intact and does not drop the space.
    await searchIn.setValue('blue ')
    await vi.advanceTimersByTimeAsync(410)
    await flushPromises()
    expect(router.currentRoute.value.query.open).toBe('qobuz:album:a1')
    expect((searchIn.element as HTMLInputElement).value).toBe('blue ')

    // Clearing the field via Backspace + debounce clears results and ?q= instead of restoring the old query.
    await searchIn.setValue('')
    await vi.advanceTimersByTimeAsync(410)
    await flushPromises()
    expect(router.currentRoute.value.query.q).toBeUndefined()
    expect(router.currentRoute.value.query.open).toBeUndefined()
    expect(wrapper.text()).not.toContain('1 of 1 album')

    // Typing a query with a trailing space preserves the trailing space across URL sync.
    await searchIn.setValue('jazz ')
    await vi.advanceTimersByTimeAsync(410)
    await flushPromises()
    expect(router.currentRoute.value.query.q).toBe('jazz')
    expect((searchIn.element as HTMLInputElement).value).toBe('jazz ')

    // Clicking Clear resets ?q= immediately and keeps focus in the search input.
    await wrapper.get('button[aria-label="Clear"]').trigger('click')
    await flushPromises()
    expect((searchIn.element as HTMLInputElement).value).toBe('')
    expect(router.currentRoute.value.query.q).toBeUndefined()
    expect(document.activeElement).toBe(searchIn.element)

    // Clearing via Enter on empty clears immediately without waiting for debounce.
    await searchIn.setValue('blue')
    await searchIn.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(router.currentRoute.value.query.q).toBe('blue')
    await searchIn.setValue('')
    await searchIn.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(router.currentRoute.value.query.q).toBeUndefined()

    // Pressing Enter retries when the current search failed.
    failQobuz = true
    await searchIn.setValue('miles')
    await searchIn.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    const failedCount = searchCalls().length
    expect(wrapper.text()).toContain("can't search right now")
    failQobuz = false
    await searchIn.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(searchCalls().length).toBe(failedCount + 1)
    expect(wrapper.text()).toContain('Blue')

    // Pressing Enter also retries a failed link resolve.
    failResolve = true
    await searchIn.setValue('https://open.qobuz.com/album/a1')
    await searchIn.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    const failedResolveCount = resolveCalls().length
    expect(wrapper.text()).toContain('UNKNOWN LINK')
    failResolve = false
    await searchIn.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(resolveCalls().length).toBe(failedResolveCount + 1)
    expect(wrapper.text()).not.toContain('UNKNOWN LINK')
  } finally {
    wrapper?.unmount()
    vi.useRealTimers()
  }
})

test('concurrent running downloads lay out Search and Downloads panels across active, queued, and idle states', async () => {
  const { readFileSync } = await import('node:fs')
  const { resolve } = await import('node:path')
  const { compileStyle, parse } = await import('vue/compiler-sfc')
  const twoRunning = [
    download(1, { source: 'qobuz', title: "Live at Red Rocks '22", artist: 'bootleg gizzard', status: 'running', tracks_done: 32, tracks_total: 86 }),
    download(2, { source: 'applemusic', title: 'Still Life (Talking)', artist: 'Pat Metheny Group', status: 'running', tracks_done: 0, tracks_total: 7 }),
  ]
  const queued = download(3, { source: 'qobuz', title: 'Queued Album', artist: 'Someone', status: 'queued', tracks_done: 0, tracks_total: 10 })
  const sources = [source('qobuz', 'Qobuz'), source('applemusic', 'Apple Music')]

  // Search with two running downloads and no queue.
  stubApi(routes({ '/api/sources': sources, '/api/downloads': list(twoRunning) }))
  const searchOnly = await mountAt('/search')
  expect(searchOnly.wrapper.findAll('.dl-now .deck')).toHaveLength(2)
  expect(searchOnly.wrapper.find('.dl-queue').exists()).toBe(false)

  // Adding a queued album and a desktop notice keeps .dl-now and .dl-queue adjacent.
  const dlStore = useDownloads()
  dlStore.items[queued.id] = queued
  dlStore.notice = { title: 'Finished', text: 'Blue', sub: 'Qobuz', cover: '', round: false, lamp: 'ok', to: null }
  await flushPromises()
  expect(searchOnly.wrapper.find('.page-side > .win.slot').exists()).toBe(true)
  expect(searchOnly.wrapper.find('.dl-now + .dl-queue').exists()).toBe(true)
  searchOnly.wrapper.unmount()

  // Search with queued downloads only renders .dl-queue without .dl-now.
  stubApi(routes({ '/api/sources': sources, '/api/downloads': list([queued]) }))
  const searchQueued = await mountAt('/search')
  expect(searchQueued.wrapper.find('.dl-now').exists()).toBe(false)
  expect(searchQueued.wrapper.find('.dl-queue').exists()).toBe(true)
  searchQueued.wrapper.unmount()

  // Downloads with two running downloads places .hist-win directly after .dl-decks with no idle card.
  stubApi(routes({ '/api/sources': sources, '/api/downloads': list([...twoRunning, queued]) }))
  const dlRunning = await mountAt('/downloads')
  expect(dlRunning.wrapper.findAll('.dl-decks > section.win')).toHaveLength(2)
  expect(dlRunning.wrapper.find('.dl-decks + .hist-win').exists()).toBe(true)
  expect(dlRunning.wrapper.find('.idle').exists()).toBe(false)
  dlRunning.wrapper.unmount()

  // Downloads when idle renders .idle and .hist-win without .dl-decks.
  stubApi(routes({ '/api/sources': sources, '/api/downloads': list([]) }))
  const dlIdle = await mountAt('/downloads')
  expect(dlIdle.wrapper.find('.dl-decks').exists()).toBe(false)
  expect(dlIdle.wrapper.find('.idle').exists()).toBe(true)
  expect(dlIdle.wrapper.find('.hist-win').exists()).toBe(true)
  dlIdle.wrapper.unmount()

  // Compiled scoped styles avoid fixed percentage/dvh height caps and keep full deck cards non-shrinking.
  const compileScoped = (rel: string) => {
    const file = resolve(__dirname, rel)
    const { descriptor } = parse(readFileSync(file, 'utf8'), { filename: file })
    return descriptor.styles.map((s, i) => {
      const res = compileStyle({ source: s.content, filename: file, id: `data-v-test${i}`, scoped: !!s.scoped })
      expect(res.errors).toEqual([])
      return res.code
    }).join('\n')
  }
  const parts = readFileSync(resolve(__dirname, '../styles/parts.css'), 'utf8')
  expect(parts).toMatch(/\.g-res\s*\{[^}]*--result-action: 160px;[^}]*var\(--result-action\)/)
  const results = compileScoped('./SearchWindow.vue')
  expect(results).toMatch(/@container \(max-width: 900px\)\s*\{\s*\.rs \.g-res[^}]*minmax\(0, 1fr\)[^}]*var\(--result-action\)/)
  expect(results).toMatch(/\.g-res \.src[^}]*text-overflow: ellipsis/)
  expect(results).toMatch(/\.g-res \.ver[^}]*text-overflow: ellipsis/)

  const searchCss = compileScoped('../pages/SearchPage.vue')
  expect(searchCss).toMatch(/\.dl-now\[data-v-test0\]\s*\{[^}]*flex:\s*0 1 auto/)
  expect(searchCss).toMatch(/\.page\s*>\s*\.page-side\[data-v-test0\]:has\(\s*>\s*\.dl-now\s*\)/)
  expect(searchCss).not.toMatch(/max-height:\s*(?:55%|45dvh)/)

  const dlCss = compileScoped('../pages/DownloadsPage.vue')
  expect(dlCss).toMatch(/\.dl-decks\[data-v-test0\]\s*\{[^}]*flex:\s*0 1 auto/)
  expect(dlCss).toMatch(/\.dl-decks\[data-v-test0\]\s*>\s*\*\s*\{[^}]*flex:\s*none/)
  expect(dlCss).toMatch(/\.dl-decks\s*\+\s*\.hist-win\[data-v-test0\]\s*\{[^}]*flex:\s*1 1 0/)
  expect(dlCss).toMatch(/\.page\s*>\s*\.dl-main\[data-v-test0\]:has\(\s*>\s*\.dl-decks\s*\)/)
  expect(dlCss).not.toMatch(/max-height:\s*(?:42%|36dvh)/)
})
