import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { ApiError, errorText, get, post } from '../api/client'
import type { Item, Page, SearchType } from '../api/types'
import { itemKey, persisted, toggleIn } from '../lib/async'
import { linkKind } from '../lib/links'
import { useSources } from './sources'

export interface SourceResults { id: string; items: Item[]; read: number; total: number; loading: boolean; error: string; rateLimited: boolean; ended: boolean }
export interface LinkResult { loading: boolean; item: Item | null; error: string }
export const typeWords: Record<SearchType, { one: string; many: string }> = {
  album: { one: 'album', many: 'albums' }, track: { one: 'track', many: 'tracks' }, artist: { one: 'artist', many: 'artists' }, playlist: { one: 'playlist', many: 'playlists' },
}
export function mergeByRank(lists: Item[][]): Item[] {
  const out: Item[] = [], longest = Math.max(0, ...lists.map((l) => l.length))
  for (let i = 0; i < longest; i++) for (const l of lists) if (l[i]) out.push(l[i]!)
  return out
}
const parseOff = (raw: string) => { try { const v = JSON.parse(raw); return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : [] } catch { return [] } }

export const useSearch = defineStore('search', () => {
  const query = ref(''), type = ref<SearchType>('album'), ran = ref(''), ranType = ref<SearchType>('album')
  const off = persisted<string[]>('shelf.sources.off', [], parseOff, JSON.stringify)
  const results = ref<SourceResults[]>([]), link = ref<LinkResult | null>(null)
  let run = 0

  const on = computed(() => useSources().enabled.filter((s) => !off.value.includes(s.id)))
  const searched = computed(() => on.value.filter((s) => s.capabilities.search.includes(type.value)))
  const items = computed(() => mergeByRank(results.value.map((r) => r.items)))
  const total = computed(() => results.value.reduce((n, r) => n + r.total, 0))
  const loading = computed(() => results.value.some((r) => r.loading) || !!link.value?.loading)
  const failed = computed(() => results.value.filter((r) => r.error))
  const canGrow = (r: SourceResults) => !r.loading && !r.error && !r.ended && r.read < r.total
  const hasMore = computed(() => results.value.some(canGrow))
  const noSources = computed(() => useSources().loaded && on.value.length === 0)

  async function fetchPage(r: SourceResults, text: string, mine: number) {
    r.loading = true; r.error = ''; r.rateLimited = false
    const q = new URLSearchParams({ source: r.id, type: type.value, q: text, limit: '20', offset: String(r.read) })
    try {
      const page = await get<Page>(`/api/search?${q}`); if (mine !== run) return
      const seen = new Set(r.items.map(itemKey))
      r.items = [...r.items, ...page.items.filter((it) => { const k = itemKey(it); if (seen.has(k)) return false; seen.add(k); return true })]
      r.read += page.items.length; r.total = page.total; r.ended = page.items.length === 0
    } catch (err) { if (mine === run) { r.error = errorText(err); r.rateLimited = err instanceof ApiError && err.status === 429 } }
    finally { if (mine === run) r.loading = false }
  }
  async function submit() {
    const text = query.value.trim(), mine = ++run; ran.value = text; ranType.value = type.value; results.value = []; link.value = null
    if (!text) return
    if (linkKind(text)) {
      link.value = { loading: true, item: null, error: '' }
      try { const item = await post<Item>('/api/resolve', { url: text }); if (mine === run) link.value = { loading: false, item, error: '' } }
      catch (err) { if (mine === run) link.value = { loading: false, item: null, error: errorText(err) } }
      return
    }
    results.value = searched.value.map((s) => ({ id: s.id, items: [], read: 0, total: 0, loading: true, error: '', rateLimited: false, ended: false }))
    await Promise.all(results.value.map((r) => fetchPage(r, text, mine)))
  }
  const loadMore = () => Promise.all(results.value.filter(canGrow).map((r) => fetchPage(r, ran.value, run)))
  async function fromRoute(q: string, t?: string) {
    const sources = useSources(); if (!sources.loaded) await sources.load().catch(() => {})
    if (t && t in typeWords) type.value = t as SearchType
    if (q !== ran.value || type.value !== ranType.value) { if (query.value.trim() !== q) query.value = q; await submit() }
  }
  const setType = (t: SearchType) => { if (type.value !== t) { type.value = t; if (ran.value && !link.value) void submit() } }
  const toggle = (id: string) => { off.value = toggleIn(off.value, id); if (ran.value && !link.value) void submit() }
  const clear = () => { run++; query.value = ''; ran.value = ''; results.value = []; link.value = null }

  return { query, type, off, ran, results, link, on, items, total, loading, failed, hasMore, noSources, submit, fromRoute, loadMore, setType, toggle, clear }
})
