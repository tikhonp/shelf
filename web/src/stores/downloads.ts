import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { ApiError, errorText, get, post } from '../api/client'
import type { Download, DownloadDetail, DownloadEvent, DownloadList, ItemStatus, Ref } from '../api/types'
import { downloadResultWord, kindWord, partialSummary } from '../lib/format'
import { useSettings } from './settings'
import { useSources } from './sources'

export interface Notice { title: string; text: string; sub: string; cover: string; round: boolean; lamp: '' | 'ok' | 'warn' | 'bad'; to: string | null }
const refKey = (s: string, k: string, id: string) => `${s}:${k}:${id}`
const stripDetail = ({ tracks: _t, children: _c, provenance_path: _p, ...rest }: DownloadDetail): Download => rest
const day = 86_400_000

export const useDownloads = defineStore('downloads', () => {
  const enabled = ref<boolean | null>(null), detecting = ref(false), detectError = ref(''), loadError = ref('')
  const items = ref<Record<number, Download>>({}), currents = ref<Record<number, string>>({}), details = ref<Record<number, DownloadDetail>>({}), detailErrors = ref<Record<number, string>>({})
  const historyNext = ref<number | null>(null), historyFloor = ref(0), notice = ref<Notice | null>(null)
  const pending = new Map<number, number>(), openDetails = new Set<number>(), detailSeq = new Map<number, number>(), refreshing = new Set<number>()
  let loadSeq = 0, inFlight: Promise<void> | null = null

  const put = (list: Download[]) => { for (const d of list) items.value[d.id] = d }
  function clear() {
    for (const id of detailSeq.keys()) detailSeq.set(id, (detailSeq.get(id) ?? 0) + 1)
    openDetails.clear(); items.value = {}; currents.value = {}; details.value = {}; detailErrors.value = {}; historyNext.value = null; historyFloor.value = 0; loadError.value = ''; notice.value = null
  }
  const loadGeneration = () => loadSeq
  function markDisabled(expectedGen?: number): boolean {
    if (expectedGen !== undefined && expectedGen !== loadSeq) return false
    loadSeq++; inFlight = null; enabled.value = false; detectError.value = ''; detecting.value = false; clear(); return true
  }

  async function load() {
    const seq = ++loadSeq; detecting.value = true
    const run = (async () => {
      try {
        const active = await get<DownloadList>('/api/downloads?status=queued,running&limit=200')
        if (seq !== loadSeq) return
        enabled.value = true; detectError.value = ''
        for (const [id, d] of Object.entries(items.value)) if (d.status === 'queued' || d.status === 'running') delete items.value[Number(id)]
        put(active.downloads)
        const [hist, failed] = await Promise.all([get<DownloadList>('/api/downloads?status=done,partial,failed,canceled,skipped&limit=50'), get<DownloadList>('/api/downloads?status=failed&limit=200')])
        if (seq !== loadSeq) return
        loadError.value = ''; items.value = {}; put(active.downloads); put(failed.downloads); put(hist.downloads); historyNext.value = hist.next; historyFloor.value = hist.next ?? 0
      } catch (err) {
        if (seq !== loadSeq) return
        if (err instanceof ApiError && err.status === 404) { enabled.value = false; detectError.value = ''; clear(); return }
        if (enabled.value !== true) detectError.value = errorText(err); else loadError.value = errorText(err); throw err
      } finally { if (seq === loadSeq) detecting.value = false }
      await Promise.allSettled([...openDetails].map((id) => fetchDetail(id, true).catch(() => {})))
    })()
    inFlight = run
    try { return await run } finally { if (inFlight === run) inFlight = null }
  }
  async function detect(force = false) {
    let run = !force && inFlight ? inFlight : load()
    while (true) { try { await run } catch {}; if (!inFlight || inFlight === run) return; run = inFlight }
  }
  async function loadMore() {
    if (historyNext.value === null) return
    const gen = loadSeq, page = await get<DownloadList>(`/api/downloads?status=done,partial,failed,canceled,skipped&limit=50&before=${historyNext.value}`)
    if (gen === loadSeq && enabled.value !== false) { put(page.downloads); historyNext.value = page.next; historyFloor.value = page.next ?? 0 }
  }
  async function fetchDetail(id: number, recordMissing = false): Promise<DownloadDetail | undefined> {
    openDetails.add(id); const seq = (detailSeq.get(id) ?? 0) + 1; detailSeq.set(id, seq)
    try {
      const d = await get<DownloadDetail>(`/api/downloads/${id}`)
      if (detailSeq.get(id) !== seq || !openDetails.has(id) || enabled.value === false) return d
      delete detailErrors.value[id]; details.value[id] = d; if (d.parent_id === null) items.value[id] = stripDetail(d); return d
    } catch (err) {
      if (detailSeq.get(id) !== seq || !openDetails.has(id) || enabled.value === false) return undefined
      if (recordMissing && ((err instanceof ApiError && err.status === 404) || !details.value[id])) {
        if (err instanceof ApiError && err.status === 404) delete details.value[id]
        detailErrors.value[id] = errorText(err); return undefined
      }
      throw err
    }
  }
  const loadDetail = (id: number) => fetchDetail(id, false)
  const closeDetail = (id: number) => { openDetails.delete(id); detailSeq.set(id, (detailSeq.get(id) ?? 0) + 1); delete details.value[id]; delete detailErrors.value[id] }
  async function fetchUnknown(id: number): Promise<boolean> {
    const gen = loadSeq; if (pending.get(id) === gen) return false; pending.set(id, gen)
    try { const d = await get<DownloadDetail>(`/api/downloads/${id}`); if (gen !== loadSeq || enabled.value === false) return false; items.value[id] = stripDetail(d); return true }
    catch { return false } finally { if (pending.get(id) === gen) pending.delete(id) }
  }
  const refreshDetail = (id: number) => { if (!refreshing.has(id)) { refreshing.add(id); setTimeout(() => { refreshing.delete(id); if (details.value[id]) loadDetail(id).catch(() => {}) }, 1000) } }

  function applyEvent(e: DownloadEvent) {
    if (enabled.value === false) return
    if (e.current) currents.value[e.id] = e.current; else if (e.status !== 'running') delete currents.value[e.id]
    const { current: _c, ...fields } = e, known = items.value[e.id], ended = e.status !== 'queued' && e.status !== 'running'
    const justEnded = ended && e.parent_id === null && pending.get(e.id) !== loadSeq && (!known || known.status === 'queued' || known.status === 'running')
    if (known) items.value[e.id] = { ...known, ...fields, started_at: known.started_at ?? (e.status === 'running' ? new Date().toISOString() : null), finished_at: known.finished_at ?? (ended ? new Date().toISOString() : null) }
    if (e.parent_id === null && (ended || !known)) { const read = fetchUnknown(e.id); if (justEnded) void read.then((ok) => { if (ok && enabled.value !== false) announce(e.id) }) }
    if (details.value[e.id]) refreshDetail(e.id); if (e.parent_id !== null && details.value[e.parent_id]) refreshDetail(e.parent_id)
  }
  function announce(id: number) {
    const d = items.value[id]; if (!d) return
    const level = useSettings().notices, failure = d.status === 'failed' || d.status === 'partial'
    if (level === 'off' || (level === 'failures' && !failure) || (!failure && d.status !== 'done')) return
    const base = { text: d.title || d.url, cover: d.cover_url, round: d.kind === 'artist', to: `/downloads/${d.id}` }
    notice.value = d.status === 'failed' ? { ...base, title: 'Failed', sub: d.error || 'The download failed', lamp: 'bad' }
      : d.status === 'partial' ? { ...base, title: downloadResultWord(d), sub: partialSummary(d), lamp: 'warn' }
      : { ...base, title: 'Downloaded', sub: [kindWord(d.kind), d.artist].filter(Boolean).join(' · '), lamp: 'ok' }
  }

  const all = computed(() => Object.values(items.value).sort((a, b) => a.id - b.id))
  const running = computed(() => all.value.filter((d) => d.status === 'running'))
  const queued = computed(() => all.value.filter((d) => d.status === 'queued'))
  const busy = computed(() => running.value.length + queued.value.length > 0)
  const history = computed(() => all.value.filter((d) => d.status !== 'queued' && d.status !== 'running' && d.id >= historyFloor.value).reverse())
  const ahead = (d: Download) => all.value.filter((x) => x.source === d.source && x.id < d.id && (x.status === 'queued' || x.status === 'running')).length
  const failedSince = (now: number) => all.value.filter((d) => d.status === 'failed' && d.finished_at && now - Date.parse(d.finished_at) < day).length
  const deskNotice = computed(() => (notice.value?.lamp ? notice.value : null))
  const byRef = computed(() => new Map(all.value.map((d) => [refKey(d.source, d.kind, d.item_id), d])))

  async function queue(ref_: Ref, opts: { format?: string; force?: boolean; title?: string; cover?: string } = {}) {
    try {
      const d = await post<Download>('/api/downloads', { ref: ref_, format: opts.format, force: opts.force }); items.value[d.id] = d
      const label = useSources().formatLabel(d.source, d.format), skipped = d.status === 'skipped', waiting = ahead(d)
      notice.value = { title: skipped ? 'Already in the library' : 'Queued', text: d.title || opts.title || '', sub: skipped ? 'Nothing to download' : [kindWord(ref_.kind), label, waiting ? `${waiting} ahead of it` : ''].filter(Boolean).join(' · '), cover: d.cover_url || opts.cover || '', round: ref_.kind === 'artist', lamp: '', to: '/downloads' }
      return d
    } catch (err) { notice.value = { title: "Couldn't queue", text: opts.title ?? '', sub: errorText(err), cover: opts.cover ?? '', round: false, lamp: 'bad', to: null }; return null }
  }
  const cancel = async (id: number) => put([await post<Download>(`/api/downloads/${id}/cancel`)])
  async function retry(id: number) { put([await post<Download>(`/api/downloads/${id}/retry`)]); if (details.value[id]) await loadDetail(id) }
  function liveStatus(ref_: Ref, known?: ItemStatus): ItemStatus | undefined {
    const d = byRef.value.get(refKey(ref_.source, ref_.kind, ref_.id)); if (!d) return known
    if (d.status === 'canceled') return known?.state === 'in_library' ? known : undefined
    return { state: d.status === 'done' || d.status === 'skipped' ? 'in_library' : d.status, download_id: d.id, tracks_done: d.tracks_done, tracks_total: d.tracks_total, tracks_failed: d.tracks_failed, tracks_unavailable: d.tracks_unavailable, error: d.error || undefined }
  }
  return {
    enabled, detecting, detectError, loadError, items, currents, details, detailErrors, historyNext, notice, deskNotice,
    load, detect, loadGeneration, markDisabled, loadMore, loadDetail, closeDetail, applyEvent, queue, cancel, retry, ahead, all, running, queued, busy, history, failedSince, liveStatus,
  }
})
