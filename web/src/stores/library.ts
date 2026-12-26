import { defineStore } from 'pinia'
import { computed, ref, shallowRef } from 'vue'
import type { LocationQuery } from 'vue-router'
import { errorText, get } from '../api/client'
import type { LibraryAlbum, LibraryCount, LibraryFilters, LibraryGenres, LibraryIndex, LibraryPage } from '../api/types'
import type { KnownField } from '../lib/tags'

export type LibrarySort = 'album' | 'artist' | 'year' | 'added'

export function libraryQuery(routeQuery: LocationQuery, fallback = '', extra: Record<string, string> = {}): Record<string, string> {
  const raw = Array.isArray(routeQuery.q) ? routeQuery.q[0] : routeQuery.q
  const s = (typeof raw === 'string' ? raw.trim() : '') || fallback.trim()
  return s ? { ...extra, q: s } : extra
}

export const useLibrary = defineStore('library', () => {
  const listScroll = ref(0), listCursor = ref(-1)
  const albums = shallowRef<LibraryAlbum[]>([]), total = ref(0), loading = ref(false), error = ref('')
  const query = ref(''), appliedQuery = ref(''), filter = ref('all'), folder = ref(''), source = ref(''), type = ref(''), sort = ref<LibrarySort>('album')
  const filters = ref<LibraryFilters | null>(null), index = ref<LibraryIndex | null>(null), knownKeys = shallowRef<KnownField[] | null>([])
  const genres = shallowRef<LibraryCount[]>([]), genreSeparators = shallowRef<string[]>([';', '/', ',']), genresReady = ref(false)
  let controller: AbortController | null = null, timer: ReturnType<typeof setTimeout> | undefined, keysLoaded = false, keysInFlight: Promise<void> | null = null
  let genresLoaded = false, genresRequested = false, genresStale = false, genresSeq = 0, genresInFlight: Promise<void> | null = null
  let indexInFlight: Promise<void> | null = null, loaded = false, stale = false, walkGen = 0, filtersSeq = 0, indexSeq = 0, sseIndexing: boolean | null = null, listKey = ''

  const currentKey = () => JSON.stringify([query.value.trim(), filter.value, folder.value, source.value, type.value, sort.value])
  function address(offset: number) {
    const p = new URLSearchParams({ sort: sort.value, limit: '100', offset: String(offset) })
    if (sort.value === 'year' || sort.value === 'added') p.set('order', 'desc')
    if (query.value.trim()) p.set('q', query.value.trim())
    if (filter.value !== 'all') p.set('filter', filter.value)
    if (folder.value) p.set('folder', folder.value)
    if (source.value) p.set('source', source.value)
    if (type.value) p.set('type', type.value)
    return `/api/library/albums?${p}`
  }
  async function fetchPage(offset: number) {
    const reqKey = currentKey()
    if (offset > 0 && reqKey !== listKey) return
    if (offset === 0) { clearTimeout(timer); timer = undefined; appliedQuery.value = query.value.trim() }
    controller?.abort(); const mine = (controller = new AbortController()), gen = walkGen
    loading.value = true; error.value = ''; let reloadAfter = false
    try {
      const page = await get<LibraryPage>(address(offset), mine.signal)
      if (offset > 0 && (reqKey !== listKey || reqKey !== currentKey())) return
      albums.value = offset === 0 ? page.albums : [...albums.value, ...page.albums]
      if (offset === 0) listKey = reqKey
      total.value = page.total; loaded = true; stale = gen !== walkGen; reloadAfter = stale && offset === 0 && controller === mine
    } catch (err) { if (!mine.signal.aborted) error.value = errorText(err) }
    finally { if (controller === mine) loading.value = false }
    if (reloadAfter) await Promise.allSettled([fetchPage(0), loadFilters()])
  }
  const load = () => fetchPage(0), more = () => fetchPage(albums.value.length)
  const hasMore = computed(() => albums.value.length < total.value)
  const filtering = computed(() => filter.value !== 'all' || folder.value !== '' || source.value !== '' || type.value !== '')
  const search = (text: string) => {
    query.value = text
    clearTimeout(timer)
    timer = setTimeout(() => {
      timer = undefined
      if (loaded && !loading.value && !error.value && currentKey() === listKey) return
      void load()
    }, 250)
  }
  const clearSearch = () => { query.value = ''; return load() }
  const cancelSearch = () => { if (timer !== undefined) { clearTimeout(timer); timer = undefined; query.value = appliedQuery.value } }
  const setSort = (s: LibrarySort) => { sort.value = s; void load() }
  const setFilter = (f: string, inFolder = '', fromSource = '', ofType = '') => { filter.value = f; folder.value = inFolder; source.value = fromSource; type.value = ofType; void load() }
  const clear = () => { query.value = ''; setFilter('all') }
  const loadFilters = async () => { const seq = ++filtersSeq, next = await get<LibraryFilters>('/api/library/filters'); if (seq === filtersSeq) filters.value = next }
  function loadGenres(): Promise<void> {
    genresRequested = true
    const seq = ++genresSeq, gen = walkGen
    let run!: Promise<void>
    run = (async () => {
      let retry = false
      try {
        const a = await get<LibraryGenres>('/api/library/genres')
        if (seq !== genresSeq) return
        genres.value = a.genres
        if (a.separators !== undefined) genreSeparators.value = a.separators
        genresReady.value = a.ready
        genresLoaded = true
        genresStale = gen !== walkGen
        retry = genresStale
      } catch {
        if (seq === genresSeq) genresStale = true
      } finally {
        if (genresInFlight === run) genresInFlight = null
      }
      if (retry) await loadGenres()
    })()
    genresInFlight = run
    return run
  }
  const ensureGenres = () => { genresRequested = true; return genresLoaded && !genresStale ? Promise.resolve() : (genresInFlight ?? loadGenres()) }
  const refreshGenres = () => (genresRequested || genresLoaded || genresReady.value ? loadGenres() : Promise.resolve())
  function loadKeys() {
    if (keysLoaded) return Promise.resolve()
    if (keysInFlight) return keysInFlight
    return (keysInFlight = get<{ fields: KnownField[] }>('/api/library/keys').then(
      (a) => { knownKeys.value = a.fields; keysLoaded = true },
      () => { knownKeys.value = null },
    ).finally(() => { keysInFlight = null }))
  }
  function loadIndex() {
    if (indexInFlight) return indexInFlight
    const seq = ++indexSeq
    return (indexInFlight = get<LibraryIndex>('/api/library/index').then((next) => { if (seq === indexSeq) index.value = next }).finally(() => { indexInFlight = null }))
  }
  const ensureLoaded = () => !loaded || stale ? Promise.allSettled([load(), loadFilters(), loadIndex()]) : Promise.allSettled([filters.value ? Promise.resolve() : loadFilters(), index.value ? Promise.resolve() : loadIndex()])
  function applyIndex(next: LibraryIndex) {
    indexSeq++; const ended = !next.indexing && (sseIndexing ?? true); sseIndexing = next.indexing; index.value = next
    if (ended) {
      walkGen++
      if (loaded) void Promise.allSettled([load(), loadFilters()]); else stale = true
      if (genresRequested || genresLoaded || genresInFlight) void loadGenres()
    }
    return ended
  }

  return { listScroll, listCursor, albums, total, loading, error, query, appliedQuery, filter, folder, source, type, sort, filters, genres, genreSeparators, genresReady, index, knownKeys, hasMore, filtering, load, more, search, clearSearch, cancelSearch, setSort, setFilter, clear, loadFilters, loadGenres, ensureGenres, refreshGenres, loadIndex, loadKeys, ensureLoaded, applyIndex }
})
