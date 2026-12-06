import { defineStore } from 'pinia'
import { computed, ref, watch } from 'vue'
import { errorText, get, post } from '../api/client'
import type { LibraryAlbumDetail, LibraryChange, LibraryTrack, SaveWarning, Suggestion, Suggestions } from '../api/types'
import { refusalOf, sameList } from '../lib/async'
import { ended } from '../lib/bulk'
import { albumCoverUrl } from '../lib/covers'
import { proposalSuggestions, withProposals } from '../lib/proposal-suggestions'
import { accept, addValue, changes, fix, keyTarget, revert, saveBody, stageEdit, type CoverEdit, type Stage, type Staged, type Target } from '../lib/tags'
import { useInbox } from './inbox'
import { useLibrary } from './library'

export interface StagedCover extends CoverEdit { preview?: string }
export interface Outcome { ok: boolean; deleting?: boolean; reason: string; message: string; changes: number; tracks: number; cover: boolean; target?: Target }
interface Held { stage: Stage; cover: StagedCover | null }
interface PendingSave { albumId: number; coverOnly: boolean; stage: Stage; cover: StagedCover | null; sent: { changes: number; tracks: number } }

function cloneStage(stage: Stage): Stage {
  const out: Stage = {}
  for (const [id, fields] of Object.entries(stage)) out[Number(id)] = Object.fromEntries(Object.entries(fields).map(([k, v]) => [k, { values: [...v.values], ...(v.anchor ? { anchor: v.anchor } : {}) }]))
  return out
}
function reconcileStage(current: Stage, submitted: Stage): Stage {
  const out: Stage = {}
  for (const [id, fields] of Object.entries(current)) {
    const sub = submitted[Number(id)] ?? {}, kept: Record<Target, Staged> = {}
    for (const [k, v] of Object.entries(fields)) if (!sub[k] || !sameList(v.values, sub[k]!.values) || (v.anchor ?? '') !== (sub[k]!.anchor ?? '')) kept[k] = v
    if (Object.keys(kept).length) out[Number(id)] = kept
  }
  return out
}
const sameCover = (a: StagedCover | null, b: StagedCover | null) => a === b || (!!a && !!b && a.upload === b.upload && !!a.delete === !!b.delete)

export const useEditor = defineStore('editor', () => {
  const album = ref<LibraryAlbumDetail | null>(null), loading = ref(false), error = ref(''), suggestError = ref('')
  const trackId = ref<number | null>(null), cursor = ref<Target | null>(null), noteOn = ref<Target | null>(null)
  const localSuggestions = ref<Suggestions | null>(null), held = ref<Record<number, Held>>({})
  const saving = ref<LibraryChange | null>(null), deleting = ref<LibraryChange | null>(null), gone = ref<number | null>(null), outcome = ref<Outcome | null>(null)
  const asks = ref<SaveWarning[] | null>(null), askKey = ref('Save anyway'), coverRev = ref(0)
  let pending: ((confirm: string[]) => Promise<void>) | null = null, moved: { change: number; album: number } | null = null
  let pendingSave: PendingSave | null = null, pendingRevSync: { albumId: number; changeId: number } | null = null
  let opening: AbortController | null = null, suggestingFor: AbortController | null = null

  const inbox = useInbox()
  const suggestions = computed(() => withProposals(localSuggestions.value, inbox.enabled && album.value ? proposalSuggestions(inbox.byAlbum[album.value.id] ?? [], album.value.tracks) : []))
  watch([() => album.value?.id, () => inbox.enabled], ([id, on]) => { if (id && on) void inbox.loadAlbum(id); else if (!id) inbox.clearAlbum() }, { immediate: true })

  const here = computed<Held>(() => (album.value && held.value[album.value.id]) || { stage: {}, cover: null })
  const stage = computed(() => here.value.stage), cover = computed(() => here.value.cover)
  const holdFor = (albumId: number, next: Partial<Held>) => { held.value = { ...held.value, [albumId]: { ...(held.value[albumId] ?? { stage: {}, cover: null }), ...next } } }
  const hold = (next: Partial<Held>) => { if (album.value) holdFor(album.value.id, next) }
  const tracks = computed(() => album.value?.tracks ?? []), readable = computed(() => tracks.value.filter((t) => !t.error))
  const selected = computed(() => tracks.value.find((t) => t.id === trackId.value) ?? null)
  const scope = computed<LibraryTrack[]>(() => (selected.value ? [selected.value] : readable.value))
  const staged = computed(() => changes(stage.value) + (cover.value ? 1 : 0))
  const kept = computed(() => Object.values(held.value).reduce((n, h) => n + changes(h.stage) + (h.cover ? 1 : 0), 0))
  const coverUrl = computed(() => (album.value ? albumCoverUrl(album.value.id, album.value.cover_v, coverRev.value) : ''))

  const read = (id: number, signal?: AbortSignal) => get<LibraryAlbumDetail>(`/api/library/albums/${id}`, signal)
  const clearOpen = () => { album.value = null; trackId.value = null; localSuggestions.value = null; outcome.value = null; asks.value = null; error.value = '' }

  async function open(id: number) {
    if (album.value?.id === id) return
    opening?.abort(); const mine = (opening = new AbortController()); clearOpen(); loading.value = true
    try { album.value = await read(id, mine.signal); if (pendingRevSync?.albumId === id) pendingRevSync = null; void loadSuggestions() } catch (err) { if (!mine.signal.aborted) error.value = errorText(err) } finally { if (opening === mine) loading.value = false }
  }
  const close = () => { opening?.abort(); suggestingFor?.abort(); clearOpen() }
  async function reload(keepOutcome = false) { if (album.value) { const id = album.value.id; album.value = await read(id); if (pendingRevSync?.albumId === id) pendingRevSync = null; if (!keepOutcome) outcome.value = null } }
  async function loadSuggestions(anchor?: string) {
    if (!album.value) return
    suggestingFor?.abort(); const mine = (suggestingFor = new AbortController()); suggestError.value = ''
    try { localSuggestions.value = await get<Suggestions>(`/api/library/albums/${album.value.id}/suggestions${anchor ? `?anchor=${encodeURIComponent(anchor)}` : ''}`, mine.signal) }
    catch (err) { if (!mine.signal.aborted) suggestError.value = errorText(err) }
  }

  const suggestionsChanged = (id: number) => { if (album.value?.id === id) void loadSuggestions() }
  const edit = (target: Target, values: string[]) => hold({ stage: stageEdit(stage.value, scope.value, target, values) })
  const drop = (target: Target) => hold({ stage: revert(stage.value, scope.value, target) })
  const add = (target: Target, value: string) => hold({ stage: addValue(stage.value, scope.value, target, value) })
  const take = (s: Suggestion, multi: boolean) => hold({ stage: accept(stage.value, readable.value, scope.value, s, multi) })
  const refusedOn = (target: Target) => (outcome.value && !outcome.value.ok && outcome.value.target === target ? outcome.value.message : '')
  const stageCover = (c: StagedCover | null) => hold({ cover: c }), discard = () => hold({ stage: {}, cover: null })
  const fixable = (issue: { kind: string; fields?: string[] }) => fix(issue, readable.value, suggestions.value, stage.value) !== null
  const applyFix = (issue: { kind: string; fields?: string[] }) => { const n = fix(issue, readable.value, suggestions.value, stage.value); if (n) hold({ stage: n }) }
  const failure = (reason: string, message: string, del = false): Outcome => ({ ok: false, deleting: del, reason, message, changes: 0, tracks: 0, cover: false })

  const ask = (warnings: SaveWarning[], again: (c: string[]) => Promise<void>, key = 'Save anyway') => { asks.value = warnings; askKey.value = key; pending = again }
  const confirmAsks = () => pending?.(asks.value?.map((w) => w.kind) ?? []), cancelAsks = () => { asks.value = null; pending = null }

  async function syncCoverRevisions(albumId: number, changeId: number): Promise<boolean> {
    try {
      const full = await get<LibraryChange>(`/api/library/changes/${changeId}`)
      if (album.value?.id === albumId) {
        const next = new Map((full.files ?? []).filter((f) => f.kind === 'audio' && f.written).map((f) => [f.track_id, f.revision]))
        album.value = { ...album.value, cover_v: '', tracks: album.value.tracks.map((t) => ({ ...t, revision: next.get(t.id) ?? t.revision })) }
      }
      if (pendingRevSync?.changeId === changeId) pendingRevSync = null; return true
    } catch { pendingRevSync = { albumId, changeId }; return false }
  }
  async function submit(path: string, body: unknown, again: (c: string[]) => Promise<void>, del = false, job?: PendingSave) {
    if (!album.value) return; outcome.value = null
    try { const ch = await post<LibraryChange>(`/api/library/albums/${album.value.id}/${path}`, body); if (del) deleting.value = ch; else { saving.value = ch; pendingSave = job ?? null }; cancelAsks() }
    catch (err) {
      const refusal = refusalOf(err)
      if (refusal?.reason === 'confirm') { ask(refusal.confirm ?? [], again, del ? 'Delete' : 'Save anyway'); return }
      asks.value = null; const target = !del ? (refusal?.field ?? (refusal?.key ? keyTarget(refusal.key) : undefined)) : undefined
      outcome.value = { ...failure(refusal?.reason ?? 'error', errorText(err), del), ...(target ? { target } : {}) }
    }
  }
  async function save(confirm: string[] = []) {
    if (!album.value) return
    const startId = album.value.id
    if (pendingRevSync?.albumId === startId) {
      const ok = await syncCoverRevisions(pendingRevSync.albumId, pendingRevSync.changeId)
      if (album.value?.id !== startId) return
      if (!ok) { outcome.value = failure('error', 'Cover was saved, but Shelf could not read the new file revisions. Try Save again.'); return }
    }
    const c = cover.value, snapStage = cloneStage(stage.value), snapCover = c ? { ...c } : null
    const body = saveBody(readable.value, snapStage, confirm, c ? { ...(c.upload ? { upload: c.upload } : {}), ...(c.delete ? { delete: true } : {}) } : undefined)
    await submit('save', body, save, false, { albumId: startId, coverOnly: false, stage: snapStage, cover: snapCover, sent: { changes: changes(snapStage), tracks: body.tracks.length } })
  }
  async function saveCoverAlone(upload: string, confirm: string[] = []) {
    if (!album.value) return
    const body = saveBody(readable.value, {}, confirm, { upload })
    await submit('save', body, (c) => saveCoverAlone(upload, c), false, { albumId: album.value.id, coverOnly: true, stage: {}, cover: cover.value ? { ...cover.value } : null, sent: { changes: 0, tracks: body.tracks.length } })
  }
  const remove = (confirm: string[] = []) => submit('delete', { confirm }, remove, true)

  async function refresh(c: LibraryChange, expectedAlbumId?: number) {
    if (!album.value || (expectedAlbumId !== undefined && album.value.id !== expectedAlbumId)) return
    const o = outcome.value
    try { const fresh = await read(c.album_id || album.value.id); if (expectedAlbumId === undefined || album.value?.id === expectedAlbumId) { album.value = fresh; outcome.value = o } } catch {}
  }
  async function settle(c: LibraryChange) {
    const job = pendingSave; pendingSave = null; saving.value = null
    const targetId = job?.albumId ?? (c.album_id || album.value?.id), isCurrent = !!album.value && album.value.id === targetId
    if (c.state === 'done') {
      const wasCoverOnly = !!job?.coverOnly, info = job?.sent ?? { changes: 0, tracks: 0 }
      if (isCurrent) { outcome.value = { ok: true, reason: '', message: '', ...info, changes: wasCoverOnly ? 0 : info.changes, cover: c.cover }; coverRev.value++; moved = { change: c.id, album: album.value!.id } }
      if (targetId !== undefined) {
        const cur = held.value[targetId] ?? { stage: {}, cover: null }, clearCover = !job || sameCover(cur.cover, job.cover)
        if (wasCoverOnly) {
          if (clearCover) holdFor(targetId, { cover: null })
          if (!(await syncCoverRevisions(targetId, c.id)) && album.value?.id === targetId) outcome.value = failure('error', 'Cover saved, but Shelf could not read the new file revisions. Press Save to retry reading them.')
        } else {
          holdFor(targetId, { stage: job ? reconcileStage(cur.stage, job.stage) : {}, ...(clearCover ? { cover: null } : {}) })
          if (isCurrent) { await refresh(c, targetId); if (album.value?.id === targetId) void loadSuggestions() }
        }
      }
      void useLibrary().load(); return
    }
    if (isCurrent) { outcome.value = failure(c.reason, c.error); if (c.state === 'partial') await refresh(c, targetId) }
  }
  function settleDelete(c: LibraryChange) {
    deleting.value = null; void useLibrary().load()
    if (c.state !== 'done') { outcome.value = failure(c.state === 'partial' ? 'partial' : c.reason, c.error, true); return }
    const { [c.album_id]: _, ...rest } = held.value; held.value = rest; gone.value = c.album_id
  }
  async function follow() {
    const m = moved; moved = null; if (!m || album.value?.id !== m.album) return
    const c = await get<LibraryChange>(`/api/library/changes/${m.change}`); if (c.album_id === m.album || album.value?.id !== m.album) return
    const keptHeld = held.value[m.album], next = await read(c.album_id)
    if (keptHeld) { const { [m.album]: _, ...rest } = held.value; held.value = { ...rest, [c.album_id]: keptHeld } }
    album.value = next
  }
  async function afterReverse(c: LibraryChange) { if (album.value) { moved = { change: c.id, album: album.value.id }; album.value = { ...album.value, cover_v: '' }; coverRev.value++; await reload().catch(() => {}) } }
  function applyChange(c: LibraryChange) {
    if (deleting.value?.id === c.id) { deleting.value = c; if (ended(c)) settleDelete(c); return }
    if (saving.value?.id === c.id) { saving.value = c; if (ended(c)) void settle(c) }
  }
  const recheck = async () => { const c = saving.value ?? deleting.value; if (c) applyChange(await get<LibraryChange>(`/api/library/changes/${c.id}`)) }

  return {
    album, loading, error, trackId, cursor, noteOn, suggestions, suggestError, saving, deleting, gone, outcome, asks, askKey,
    held, stage, cover, tracks, readable, selected, scope, staged, kept, coverUrl,
    open, close, reload, loadSuggestions, suggestionsChanged, edit, drop, add, take, refusedOn, stageCover, discard, fixable, applyFix,
    save, saveCoverAlone, remove, ask, confirmAsks, cancelAsks, applyChange, recheck, follow, afterReverse,
  }
})
