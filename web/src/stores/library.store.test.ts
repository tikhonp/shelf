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
