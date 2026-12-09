import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'
import type { LibraryFilters, LibraryIndex, LibraryPage } from '../api/types'
import { stubApi } from '../testing/api'
import { useLibrary } from './library'

function deferred<T>() {
  let resolve!: (v: T) => void
  const promise = new Promise<T>((r) => { resolve = r })
  return { promise, resolve }
}

const idx = (indexing: boolean): LibraryIndex => ({
  indexing, ready: true, albums: 1, tracks: 1, read: 0, error: '',
})

const filters = (albums: number): LibraryFilters => ({
  albums, issues: 0, no_mbid: 0, no_source: 0, kinds: [], folders: [], sources: [], types: [],
})

beforeEach(() => setActivePinia(createPinia()))
afterEach(() => vi.unstubAllGlobals())

test('HTTP loadIndex returning idle between SSE start and finish does not suppress walk-end refresh', async () => {
  let albumCalls = 0
  let filterCalls = 0
  stubApi({
    '/api/library/index': () => idx(false),
    '/api/library/albums': (): LibraryPage => {
      albumCalls++
      return { albums: [], total: albumCalls, limit: 100, offset: 0 }
    },
    '/api/library/filters': () => {
      filterCalls++
      return filters(filterCalls)
    },
  })

  const store = useLibrary()
  expect(store.applyIndex(idx(true))).toBe(false)
  await store.loadIndex()
  expect(store.index?.indexing).toBe(false)

  // SSE completion arrives after the HTTP poll already observed idle.
  expect(store.applyIndex(idx(false))).toBe(true)
  await store.ensureLoaded()
  expect(albumCalls).toBe(1)
  expect(filterCalls).toBe(1)

  // A subsequent walk completing while loaded reloads both albums and filters.
  expect(store.applyIndex(idx(true))).toBe(false)
  await store.loadIndex()
  expect(store.applyIndex(idx(false))).toBe(true)
  await vi.waitFor(() => {
    expect(albumCalls).toBe(2)
    expect(filterCalls).toBe(2)
  })
})

test('older loadFilters response cannot overwrite a newer post-walk response', async () => {
  const first = deferred<LibraryFilters>()
  const second = deferred<LibraryFilters>()
  let n = 0
  stubApi({
    '/api/library/filters': () => (++n === 1 ? first.promise : second.promise),
  })

  const store = useLibrary()
  const p1 = store.loadFilters()
  const p2 = store.loadFilters()
  second.resolve(filters(2))
  await p2
  expect(store.filters?.albums).toBe(2)

  first.resolve(filters(1))
  await p1
  expect(store.filters?.albums).toBe(2)
})

test('loading more during a pending search does not cancel the debounce or append to stale results', async () => {
  vi.useFakeTimers()
  const urls: string[] = []
  const album = (id: number): LibraryPage['albums'][number] => ({ id, folder: `f/${id}`, title: `Album ${id}`, artist: 'A', year: 2020, tracks: 1, duration: 100, size: 1000, added_at: '2026-01-01T00:00:00Z', quality: 'FLAC 16/44.1', navidrome_id: '', has_mbid: false, source: { id: '', name: '' }, cover_v: '', lamp: false, issues: [] })
  stubApi({
    '/api/library/albums': (url: string): LibraryPage => {
      urls.push(url)
      if (url.includes('q=two')) return { albums: [album(2)], total: 1, limit: 100, offset: 0 }
      return { albums: [album(1)], total: 2, limit: 100, offset: 0 }
    },
  })

  try {
    const store = useLibrary()
    await store.load()
    expect(store.albums.map((a) => a.id)).toEqual([1])

    store.search('two')
    await store.more()
    expect(urls.filter((u) => u.includes('offset=1'))).toEqual([])
    expect(store.albums.map((a) => a.id)).toEqual([1])

    await vi.advanceTimersByTimeAsync(250)
    expect(urls.some((u) => u.includes('q=two') && u.includes('offset=0'))).toBe(true)
    expect(store.albums.map((a) => a.id)).toEqual([2])
  } finally {
    vi.useRealTimers()
  }
})

test('in-flight pagination does not append stale results after a new query is typed before debounce fires', async () => {
  vi.useFakeTimers()
  const page2 = deferred<LibraryPage>()
  const album = (id: number): LibraryPage['albums'][number] => ({ id, folder: `f/${id}`, title: `Album ${id}`, artist: 'A', year: 2020, tracks: 1, duration: 100, size: 1000, added_at: '2026-01-01T00:00:00Z', quality: 'FLAC 16/44.1', navidrome_id: '', has_mbid: false, source: { id: '', name: '' }, cover_v: '', lamp: false, issues: [] })
  stubApi({
    '/api/library/albums': (url: string): LibraryPage | Promise<LibraryPage> => {
      if (url.includes('q=two')) return { albums: [album(3)], total: 1, limit: 100, offset: 0 }
      if (url.includes('offset=1')) return page2.promise
      return { albums: [album(1)], total: 2, limit: 100, offset: 0 }
    },
  })

  try {
    const store = useLibrary()
    await store.load()
    const loadingMore = store.more()
    store.search('two')
    page2.resolve({ albums: [album(2)], total: 2, limit: 100, offset: 1 })
    await loadingMore
    expect(store.albums.map((a) => a.id)).toEqual([1])

    await vi.advanceTimersByTimeAsync(250)
    expect(store.albums.map((a) => a.id)).toEqual([3])
  } finally {
    vi.useRealTimers()
  }
})

test('load and clearSearch run immediately and trailing whitespace skips redundant reloads', async () => {
  vi.useFakeTimers()
  try {
    const urls: string[] = []
    const album = (id: number): LibraryPage['albums'][number] => ({ id, folder: `f/${id}`, title: `Album ${id}`, artist: 'A', year: 2020, tracks: 1, duration: 100, size: 1000, added_at: '2026-01-01T00:00:00Z', quality: 'FLAC 16/44.1', navidrome_id: '', has_mbid: false, source: { id: '', name: '' }, cover_v: '', lamp: false, issues: [] })
    stubApi({
      '/api/library/albums': (url: string): LibraryPage => {
        urls.push(url)
        return { albums: [album(1)], total: 1, limit: 100, offset: 0 }
      },
    })

    const store = useLibrary()
    await store.load()
    urls.length = 0

    store.search('two')
    await store.load()
    expect(urls).toHaveLength(1)
    expect(urls[0]).toContain('q=two')
    expect(store.appliedQuery).toBe('two')

    await vi.advanceTimersByTimeAsync(300)
    expect(urls).toHaveLength(1)

    store.search('two ')
    await vi.advanceTimersByTimeAsync(300)
    expect(urls).toHaveLength(1)
    expect(store.query).toBe('two ')

    store.search('three')
    store.cancelSearch()
    expect(store.query).toBe('two')
    await vi.advanceTimersByTimeAsync(300)
    expect(urls).toHaveLength(1)

    store.search('')
    await store.clearSearch()
    expect(urls).toHaveLength(2)
    expect(urls[1]).not.toContain('q=')
    expect(store.appliedQuery).toBe('')
    await vi.advanceTimersByTimeAsync(300)
    expect(urls).toHaveLength(2)
  } finally {
    vi.useRealTimers()
  }
})
