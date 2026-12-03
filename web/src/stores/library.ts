import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { errorText, get } from '../api/client'
import type { LibraryAlbum, LibraryFilters, LibraryIndex, LibraryPage } from '../api/types'

export type LibrarySort = 'album' | 'artist' | 'year' | 'added'

const pageSize = 100
const searchWait = 250

// The album list and what the filter menu offers.
export const useLibrary = defineStore('library', () => {
  const albums = ref<LibraryAlbum[]>([])
  const total = ref(0)
  const loading = ref(false)
  const error = ref('')
  const query = ref('')
  const filter = ref('all')
  const folder = ref('')
  // A source's ID, or 'none' for the albums no source is known for.
  const source = ref('')
  // A release type, lower case, or 'none' for the albums with no type.
  const type = ref('')
  const sort = ref<LibrarySort>('album')
  const filters = ref<LibraryFilters | null>(null)
  const index = ref<LibraryIndex | null>(null)
  let controller: AbortController | null = null
  let timer: ReturnType<typeof setTimeout> | undefined
  let indexInFlight: Promise<void> | null = null
  let loaded = false
  let stale = false
  let walkGen = 0
  let filtersSeq = 0
  let indexSeq = 0
  let sseIndexing: boolean | null = null

  function address(offset: number) {
    const p = new URLSearchParams({ sort: sort.value, limit: String(pageSize), offset: String(offset) })
    // Newest first is what a year or a date is sorted for.
    if (sort.value === 'year' || sort.value === 'added') p.set('order', 'desc')
    if (query.value.trim()) p.set('q', query.value.trim())
    if (filter.value !== 'all') p.set('filter', filter.value)
    if (folder.value) p.set('folder', folder.value)
    if (source.value) p.set('source', source.value)
    if (type.value) p.set('type', type.value)
    return `/api/library/albums?${p}`
  }

  async function fetchPage(offset: number) {
    controller?.abort()
    const mine = new AbortController()
    controller = mine
    const gen = walkGen
    loading.value = true
    error.value = ''
    let reloadAfter = false
    try {
      const page = await get<LibraryPage>(address(offset), mine.signal)
      albums.value = offset === 0 ? page.albums : [...albums.value, ...page.albums]
      total.value = page.total
      loaded = true
      if (gen !== walkGen) {
        stale = true
        reloadAfter = offset === 0 && controller === mine
      } else {
        stale = false
      }
    } catch (err) {
      if (!mine.signal.aborted) error.value = errorText(err)
    } finally {
      if (controller === mine) loading.value = false
    }
    if (reloadAfter) {
      await Promise.allSettled([fetchPage(0), loadFilters()])
    }
  }

  const load = () => fetchPage(0)
  const more = () => fetchPage(albums.value.length)
  const hasMore = computed(() => albums.value.length < total.value)

  function search(text: string) {
    query.value = text
    clearTimeout(timer)
    timer = setTimeout(() => void load(), searchWait)
  }

  function setSort(s: LibrarySort) {
    sort.value = s
    void load()
  }

  function setFilter(f: string, inFolder = '', fromSource = '', ofType = '') {
    filter.value = f
    folder.value = inFolder
    source.value = fromSource
    type.value = ofType
    void load()
  }

  function clear() {
    query.value = ''
    setFilter('all')
  }

  async function loadFilters() {
    const seq = ++filtersSeq
    const next = await get<LibraryFilters>('/api/library/filters')
    if (seq === filtersSeq) filters.value = next
  }

  async function loadIndex() {
    if (indexInFlight) return indexInFlight
    const seq = ++indexSeq
    indexInFlight = (async () => {
      try {
        const next = await get<LibraryIndex>('/api/library/index')
        if (seq === indexSeq) index.value = next
      } finally {
        indexInFlight = null
      }
    })()
    return indexInFlight
  }

  function ensureLoaded() {
    if (!loaded || stale) {
      return Promise.allSettled([load(), loadFilters(), loadIndex()])
    }
    return Promise.allSettled([filters.value ? Promise.resolve() : loadFilters(), index.value ? Promise.resolve() : loadIndex()])
  }

  // A walk that ends changes what the list holds, and one running on an empty
  // index fills it as it goes. Only refetch immediately when the Library list
  // has been loaded; otherwise mark stale so the next visit reloads cleanly.
  function applyIndex(next: LibraryIndex) {
    indexSeq++
    // Track walk transitions from SSE events independently of HTTP loadIndex polls.
    const ended = !next.indexing && (sseIndexing ?? true)
    sseIndexing = next.indexing
    index.value = next
    if (ended) {
      walkGen++
      if (loaded) void Promise.allSettled([load(), loadFilters()])
      else stale = true
    }
    return ended
  }

  const filtering = computed(() => filter.value !== 'all' || folder.value !== '' || source.value !== '' || type.value !== '')

  return { albums, total, loading, error, query, filter, folder, source, type, sort, filters, index, hasMore, filtering, load, more, search, setSort, setFilter, clear, loadFilters, loadIndex, ensureLoaded, applyIndex }
})
