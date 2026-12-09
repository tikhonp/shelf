import { defineStore } from 'pinia'
import { computed, reactive, ref } from 'vue'
import type { LocationQuery } from 'vue-router'
import {
  errorCode, listOf, newRequestId,
  type AcceptAnswer, type CoverOp, type InboxInfo, type Op, type OpDecision, type Preview, type PreviewAnswer,
  type ProposalDetail, type ProposalPage, type ProposalSummary, type Refusal, type RevisionOp, type TagOp, type Warning,
} from '../api/agents'
import { ApiError, errorText, get, post } from '../api/client'
import type { LibraryChange } from '../api/types'
import { mergeById, sameList, toggleIn } from '../lib/async'
import { count } from '../lib/format'
import { opLabel, opName, previewCounts, trackLabel } from '../lib/inbox'

export type StateFilter = 'pending' | 'reviewed' | 'withdrawn' | 'all'
export interface Filters { state: StateFilter; album: number | null; kind: '' | 'tag' | 'cover'; connection: number | null; q?: string }
export interface DraftTarget { type: Op['type']; field?: string; tag_key?: string; action?: CoverOp['action']; track_ids: number[] }
export interface Draft { target?: DraftTarget; label?: string; tracks: Record<number, string[]>; dropped: number[]; every_track?: boolean }
export interface DraftConflict { opId: string; originalLabel: string; currentLabel: string; reason: string; text: string }
export interface DroppedDraft { opId: string; label: string; reason: string; text: string }
export interface DeclineSnapshot { revision: number; ops: string[]; names?: string[] }
export interface Cascade { op: string; on: boolean; moved: string[] }

const states: StateFilter[] = ['pending', 'reviewed', 'withdrawn', 'all']
const one = (v: unknown) => (Array.isArray(v) ? v[0] : v)
const posId = (v: unknown) => { const n = Number(one(v)); return Number.isInteger(n) && n > 0 ? n : null }
export const filtersFromQuery = (q: LocationQuery): Filters => {
  const s = String(one(q.state) ?? ''), k = String(one(q.kind) ?? ''), text = one(q.q)
  return { state: states.includes(s as StateFilter) ? (s as StateFilter) : 'pending', album: posId(q.album), kind: k === 'tag' || k === 'cover' ? k : '', connection: posId(q.agent), q: typeof text === 'string' ? text : '' }
}
export const filtersToQuery = (f: Filters): Record<string, string> => {
  const text = (f.q ?? '').trim()
  return {
    ...(f.state !== 'pending' ? { state: f.state } : {}), ...(f.album ? { album: String(f.album) } : {}),
    ...(f.kind ? { kind: f.kind } : {}), ...(f.connection ? { agent: String(f.connection) } : {}),
    ...(text ? { q: text } : {}),
  }
}

const sorted = (xs: string[]) => [...xs].sort(), typed = (vs: string[]) => vs.filter((v) => v.trim() !== '')
const targetOf = (op: Op): DraftTarget => op.type === 'cover' ? { type: 'cover', action: op.action, track_ids: [] } : { type: 'tag', field: op.field, tag_key: op.tag_key, track_ids: op.tracks.map((t) => t.track_id).sort((a, b) => a - b) }
const sameTargetKind = (a: DraftTarget, b: DraftTarget) => a.type === b.type && (a.type === 'cover' ? a.action === b.action : (a.field ?? '') === (b.field ?? '') && (a.tag_key ?? '') === (b.tag_key ?? ''))
const sameTarget = (a: DraftTarget, b: DraftTarget) => sameTargetKind(a, b) && a.track_ids.length === b.track_ids.length && a.track_ids.every((id, i) => id === b.track_ids[i])
const isStaleDetail = (next: ProposalDetail, cur: ProposalDetail | null) =>
  !!cur && cur.id === next.id && (next.head !== cur.head ? next.head < cur.head : next.events.length < cur.events.length || next.acceptances.length < cur.acceptances.length || (cur.state === 'withdrawn' && next.state !== 'withdrawn'))

function formatDraftText(draft: Draft, d: ProposalDetail | null): string {
  if (draft.target?.type === 'cover') return draft.every_track ? 'Embed in every track' : 'Folder and tracks with a cover'
  const entries = Object.entries(draft.tracks).map(([tid, vals]) => [Number(tid), typed(vals)] as const).sort(([a], [b]) => a - b), parts: string[] = []
  if (entries.length) {
    const first = entries[0]![1]
    parts.push(entries.every(([, v]) => sameList(v, first)) ? (first.length ? first.join(' / ') : 'Removed')
      : entries.map(([tid, vals]) => `${d ? trackLabel(d, tid) : `Track ${tid}`}: ${vals.length ? vals.join(' / ') : 'Removed'}`).join('; '))
  }
  if (draft.dropped.length) parts.push(`${count(draft.dropped.length, 'track')} left out`)
  return parts.join(' · ')
}

export function retryable(d: ProposalDetail, op: OpDecision): boolean {
  if (d.state === 'withdrawn' || op.decision !== 'accepted' || op.acceptance == null || !d.current.ops.some((c) => c.id === op.id) || d.live?.op_unchanged?.[op.id]) return false
  const a = d.acceptances.find((x) => x.id === op.acceptance)
  return !!a && !a.via_save && !a.outcome.expired && !a.outcome.undone && (a.outcome.state === 'partial' || (a.outcome.state === 'failed' && (a.outcome.written ?? 0) === 0))
}
export const held = (d: ProposalDetail, opId: string) => !!d.live?.op_unchanged?.[opId] && d.ops.some((o) => o.id === opId && o.decision === 'pending')
export const selectable = (d: ProposalDetail, opId: string) => {
  if (d.state === 'withdrawn') return false
  const op = d.ops.find((o) => o.id === opId)
  return !!op && d.current.ops.some((o) => o.id === opId) && (op.decision === 'pending' || retryable(d, op))
}
export function needs(ops: Op[], opId: string): string[] {
  const out = new Set<string>(), walk = (id: string) => { for (const r of ops.find((o) => o.id === id)?.requires ?? []) if (r !== opId && !out.has(r)) { out.add(r); walk(r) } }
  walk(opId); return [...out]
}
export function ordered(ops: Op[]): Op[] {
  const out: Op[] = [], seen = new Set<string>()
  const visit = (op: Op, path: Set<string>) => {
    if (seen.has(op.id) || path.has(op.id)) return
    path.add(op.id); for (const r of op.requires ?? []) { const dep = ops.find((o) => o.id === r); if (dep) visit(dep, path) }
    seen.add(op.id); out.push(op)
  }
  for (const op of ops) visit(op, new Set()); return out
}

function makeRunner(step: () => Promise<void>, stillValid: () => boolean = () => true) {
  let active: Promise<void> | null = null, queued = false, token = 0, curKey: unknown
  return {
    run(mode: 'dedupe' | 'coalesce' | 'replace', key?: unknown) {
      if (mode !== 'replace' && active && curKey === key) { if (mode === 'coalesce') queued = true; return active }
      const myToken = ++token; curKey = key
      return (active = (async () => {
        try { await step(); while (queued && token === myToken && stillValid()) { queued = false; await step() } }
        finally { if (token === myToken) { active = null; curKey = undefined } }
      })())
    },
    cancel() { queued = false; token++; active = null; curKey = undefined },
  }
}

export const useInbox = defineStore('inbox', () => {
  const enabled = ref<boolean | null>(null), info = ref<InboxInfo | null>(null), detecting = ref(false), detectError = ref('')
  const detectRunner = makeRunner(async () => {
    detecting.value = true
    try { info.value = await get<InboxInfo>('/api/inbox'); enabled.value = true; detectError.value = '' }
    catch (err) { if (err instanceof ApiError && err.status === 404) { enabled.value = false; info.value = null; detectError.value = '' } else detectError.value = errorText(err) }
    finally { detecting.value = false }
  })
  const detect = (refresh = false) => detectRunner.run(refresh ? 'coalesce' : 'dedupe')

  const filters = reactive<Filters>({ state: 'pending', album: null, kind: '', connection: null, q: '' })
  const proposals = ref<ProposalSummary[]>([]), next = ref<number | null>(null), listLoading = ref(false), listError = ref('')
  let listSeq = 0, listLoaded = false, loadedPages = 0, failedListOp: 'load' | 'more' | 'refresh' | null = null

  function listPath(before?: number) {
    const p = new URLSearchParams({ state: filters.state, limit: '50' })
    const text = (filters.q ?? '').trim()
    if (filters.album) p.set('album', String(filters.album)); if (filters.kind) p.set('kind', filters.kind)
    if (filters.connection) p.set('connection', String(filters.connection)); if (text) p.set('q', text)
    if (before != null) p.set('before', String(before))
    return `/api/inbox/proposals?${p}`
  }

  const refreshRunner = makeRunner(() => fetchList('refresh'), () => listLoaded)
  async function fetchList(mode: 'load' | 'more' | 'refresh') {
    if (mode === 'more' && (next.value === null || listLoading.value || failedListOp === 'refresh')) return
    const seq = mode === 'more' ? listSeq : ++listSeq
    if (mode === 'load') refreshRunner.cancel()
    failedListOp = null; listLoading.value = true; if (mode !== 'refresh') listError.value = ''
    try {
      if (mode === 'more') {
        const page = await get<ProposalPage>(listPath(next.value!))
        if (seq !== listSeq) return
        proposals.value = mergeById(proposals.value, page.proposals); next.value = page.next ?? null; loadedPages = Math.max(loadedPages, 1) + 1
      } else {
        const pages = mode === 'refresh' ? Math.max(1, loadedPages) : 1
        let items: ProposalSummary[] = [], cursor: number | null = null, fetched = 0
        while (fetched < pages) {
          const page: ProposalPage = await get<ProposalPage>(listPath(cursor ?? undefined))
          if (seq !== listSeq) return
          items = mergeById(items, page.proposals); cursor = page.next ?? null; fetched++; if (cursor === null) break
        }
        if (seq === listSeq) { proposals.value = items; next.value = cursor; listLoaded = true; loadedPages = fetched; listError.value = '' }
      }
    } catch (err) { if (seq === listSeq) { failedListOp = mode; listError.value = errorText(err) } }
    finally { if (seq === listSeq) listLoading.value = false }
  }

  const loadList = () => fetchList('load'), moreList = () => fetchList('more')
  const refreshList = (coalesce = false) => listLoaded ? refreshRunner.run(coalesce ? 'coalesce' : 'replace') : Promise.resolve()
  const retryList = () => (failedListOp === 'refresh' ? refreshList() : failedListOp === 'more' && next.value !== null ? moreList() : loadList())
  function setFilters(f: Filters) {
    const nextQ = (f.q ?? '').trim(), prevQ = (filters.q ?? '').trim()
    const same = f.state === filters.state && f.album === filters.album && f.kind === filters.kind && f.connection === filters.connection && nextQ === prevQ
    Object.assign(filters, { ...f, q: f.q ?? '' })
    if (!same) { proposals.value = []; next.value = null; listError.value = ''; listLoaded = false; loadedPages = 0; failedListOp = null }
    if (!same || !listLoaded) void loadList()
  }

  const detailId = ref<number | null>(null), detail = ref<ProposalDetail | null>(null)
  const detailLoading = ref(false), detailRefreshing = ref(false), detailError = ref(''), detailMissing = ref(false)
  const selected = ref<string[]>([]), drafts = ref<Record<string, Draft>>({}), droppedDrafts = ref<DroppedDraft[]>([])
  const replyDraft = ref(''), replyAsking = ref(false), declining = ref(false), declineSnap = ref<DeclineSnapshot | null>(null), declineReason = ref('')
  const selection = ref<PreviewAnswer | null>(null), selectionKey = ref(''), reviewRequired = ref(false)
  const lastAccepted = ref<AcceptAnswer | null>(null), previewing = ref(false), confirm = ref<string[]>([])
  const cascade = ref<Cascade | null>(null), error = ref(''), notice = ref(''), busy = ref(false), headSeen = ref(0)
  let reviewSeq = 0, savingReview: number | null = null, detailSeq = 0, previewSeq = 0, recoveringKey = ''
  let reviewedDigests = new Map<string, string>(), lastDigest: string | null = null, revisionChanged = false, selectionChanged = false
  let attempt: { key: string; id: string } | null = null

  const clearSelection = (requireReview: boolean) => { ++previewSeq; previewing.value = false; selection.value = null; selectionKey.value = ''; if (requireReview) reviewRequired.value = true }
  const detailRunner = makeRunner(async () => {
    const pid = detailId.value; if (pid === null) return
    const seq = ++detailSeq, review = reviewSeq; detailLoading.value = !detail.value; detailRefreshing.value = true
    try {
      const d = await get<ProposalDetail>(`/api/inbox/proposals/${pid}`)
      if (seq !== detailSeq || review !== reviewSeq) return
      if (!isStaleDetail(d, detail.value)) take(d)
      detailError.value = ''; detailMissing.value = false
    } catch (err) {
      if (seq === detailSeq) { detailMissing.value = err instanceof ApiError && err.status === 404; detailError.value = detailMissing.value ? 'This proposal is no longer available.' : errorText(err) }
    } finally { if (seq === detailSeq) { detailLoading.value = false; detailRefreshing.value = false } }
  }, () => detailId.value !== null)
  const loadDetail = (coalesce = false) => detailId.value === null ? Promise.resolve() : detailRunner.run(coalesce ? 'coalesce' : 'replace', detailId.value)

  function reset() {
    ++reviewSeq; clearSelection(false); reviewRequired.value = false; detailRunner.cancel(); recoveringKey = ''; reviewedDigests = new Map(); lastDigest = null; revisionChanged = false; selectionChanged = false; attempt = null
    detailRefreshing.value = false; detail.value = null; selected.value = []; drafts.value = {}; droppedDrafts.value = []
    replyDraft.value = ''; replyAsking.value = false; declining.value = false; declineSnap.value = null; declineReason.value = ''
    lastAccepted.value = null; confirm.value = []; cascade.value = null; error.value = ''; notice.value = ''; detailError.value = ''; detailMissing.value = false; headSeen.value = 0
  }
  async function open(pid: number) { if (detailId.value !== pid) { detailId.value = pid; reset() }; await loadDetail() }
  function close() { detailId.value = null; ++detailSeq; reset() }
  const checkFiles = () => { error.value = ''; return loadDetail() }
  const keyOf = (rev: number, ops: string[]) => JSON.stringify([rev, sorted(ops)]), opsKeyOf = (ops: string[]) => JSON.stringify(sorted(ops))

  function take(d: ProposalDetail, fromSave = false) {
    const prev = detail.value, first = prev === null || prev.id !== d.id; detail.value = d
    if (!first && d.head !== prev.head) {
      if (fromSave) { reviewedDigests = new Map(); lastDigest = null; revisionChanged = false; selectionChanged = false } else revisionChanged = true
    }
    const openOps = d.state === 'withdrawn' ? new Set<string>() : new Set(d.ops.filter((o) => o.decision === 'pending' && d.current.ops.some((c) => c.id === o.id)).map((o) => o.id))
    const kept: Record<string, Draft> = {}, newlyDropped: DroppedDraft[] = []
    for (const [k, draft] of Object.entries(drafts.value)) {
      if (openOps.has(k)) { kept[k] = draft; continue }
      const dec = d.ops.find((o) => o.id === k)?.decision
      newlyDropped.push({ opId: k, label: draft.label ?? opName((prev ?? d).current.ops, k), reason: d.state === 'withdrawn' ? 'withdrawn' : dec && dec !== 'pending' ? dec : 'removed', text: formatDraftText(draft, prev ?? d) })
    }
    drafts.value = kept
    if (newlyDropped.length) { const rep = new Set(newlyDropped.map((x) => x.opId)); droppedDrafts.value = [...droppedDrafts.value.filter((x) => !rep.has(x.opId)), ...newlyDropped] }
    if (first) { selected.value = d.ops.filter((o) => selectable(d, o.id)).map((o) => o.id); headSeen.value = d.head; selectionChanged = false }
    else {
      const prevOpsKey = opsKeyOf(selected.value); selected.value = selected.value.filter((o) => selectable(d, o))
      const removed = selected.value.filter((o) => needs(d.current.ops, o).some((r) => selectable(d, r) && !selected.value.includes(r)))
      if (removed.length) {
        const req = needs(d.current.ops, removed[0]!).find((r) => selectable(d, r) && !selected.value.includes(r))!
        selected.value = selected.value.filter((o) => !removed.includes(o)); cascade.value = { op: req, on: false, moved: removed }
      }
      if (!fromSave && opsKeyOf(selected.value) !== prevOpsKey) selectionChanged = true
      if (d.head !== headSeen.value && Object.keys(drafts.value).length && !draftConflicts.value.length)
        notice.value = `Revision ${d.head} arrived while you edited. Your values are kept; check them against it before you save.`
      if (!Object.keys(drafts.value).length) headSeen.value = d.head
    }
    const ops = sorted(selected.value), allPending = sorted([...openOps])
    if (d.state !== 'withdrawn' && !d.acceptances.length && d.live?.preview && !d.live.refusal && allPending.length && sameList(ops, allPending) && !ops.every((o) => held(d, o)) && allPending.every((id) => needs(d.current.ops, id).every((dep) => openOps.has(dep)))) {
      ++previewSeq; previewing.value = false; recoveringKey = ''
      setSelection({ preview: d.live.preview, refusal: null, missing: [...new Set((d.live.preview.warnings ?? []).map((w) => w.kind))] }, keyOf(d.head, ops), opsKeyOf(ops))
    } else void refreshPreview(true)
  }

  const dismissDroppedDraft = (opId?: string) => { droppedDrafts.value = opId === undefined ? [] : droppedDrafts.value.filter((x) => x.opId !== opId) }
  function setSelection(answer: PreviewAnswer, key: string, opsKey: string) {
    const previous = selection.value?.preview?.warnings ?? [], digest = answer.refusal ? undefined : answer.preview?.digest
    const reviewed = reviewedDigests.get(opsKey), expected = selectionChanged ? lastDigest : (reviewed ?? (revisionChanged ? lastDigest : undefined))
    const changed = digest !== undefined && expected != null && expected !== digest
    if (changed) reviewRequired.value = true
    if (digest !== undefined) { if (reviewed === undefined && !changed) reviewedDigests.set(opsKey, digest); lastDigest = digest; revisionChanged = false; selectionChanged = false }
    const unchanged = new Set((answer.preview?.warnings ?? []).filter((w) => previous.some((p) => p.kind === w.kind && p.message === w.message)).map((w) => w.kind))
    selection.value = { preview: answer.preview ?? null, refusal: answer.refusal ?? null, missing: answer.missing ?? [] }
    selectionKey.value = key; confirm.value = changed ? [] : confirm.value.filter((k) => unchanged.has(k))
  }

  async function refreshPreview(force = false) {
    const d = detail.value
    if (!d || selected.value.every((o) => held(d, o))) {
      clearSelection(false); if (!d || !d.ops.some((o) => selectable(d, o.id) && !held(d, o.id))) reviewRequired.value = false; selectionChanged = false; return
    }
    const ops = sorted(selected.value), key = keyOf(d.head, ops), opsKey = opsKeyOf(ops)
    if (!force && !previewing.value && key === selectionKey.value && selection.value) return
    const seq = ++previewSeq; previewing.value = true
    try {
      const answer = await post<PreviewAnswer>(`/api/inbox/proposals/${d.id}/preview`, { revision: d.head, ops })
      if (seq === previewSeq) { recoveringKey = ''; setSelection(answer, key, opsKey) }
    } catch (err) {
      if (seq !== previewSeq) return
      const body = err instanceof ApiError ? err.body : undefined, code = errorCode(body)
      if (code === 'stale_revision' || code === 'decided_op') {
        clearSelection(true); error.value = code === 'stale_revision' ? 'The proposal has a new revision. Check it before accepting.' : 'One of the selected fields has already been decided.'
        if (recoveringKey !== key) { recoveringKey = key; void loadDetail() }; return
      }
      if (err instanceof ApiError && err.status === 422) {
        if (code === 'unchanged' && recoveringKey !== key) { recoveringKey = key; clearSelection(true); void loadDetail(); return }
        setSelection({ preview: null, refusal: (body as { refusal?: Refusal } | undefined)?.refusal ?? { error: err.message, reason: code || 'refused' }, missing: [] }, key, opsKey); return
      }
      clearSelection(false); error.value = errorText(err)
    } finally { if (seq === previewSeq) previewing.value = false }
  }

  function switchFields(ids: string[], on: boolean, label?: string) {
    const d = detail.value; if (!d) return
    const targets = new Set(ids.filter((id) => selectable(d, id) && (on || !held(d, id)))), prev = new Set(selected.value), nextSet = new Set(prev)
    const req = new Set(on ? [...targets].flatMap((id) => needs(d.current.ops, id)) : []), moved: string[] = []
    for (const id of d.current.ops.map((o) => o.id)) {
      if (!selectable(d, id) || (!targets.has(id) && !(on ? req.has(id) : needs(d.current.ops, id).some((dep) => targets.has(dep))))) continue
      if (on) nextSet.add(id); else nextSet.delete(id)
      if (!targets.has(id) && prev.has(id) !== on) moved.push(id)
    }
    if (on) for (const o of d.current.ops) if (held(d, o.id) && needs(d.current.ops, o.id).every((id) => !selectable(d, id) || nextSet.has(id))) nextSet.add(o.id)
    selected.value = [...nextSet]; selectionChanged = false; cascade.value = label && moved.length ? { op: label, on, moved } : null; error.value = ''; void refreshPreview()
  }
  const toggle = (opId: string) => switchFields([opId], !selected.value.includes(opId), opId)
  function selectAll(on: boolean) {
    const d = detail.value; if (!d) return
    if (on) return switchFields(d.current.ops.map((o) => o.id), true)
    selected.value = d.ops.filter((o) => selectable(d, o.id) && held(d, o.id)).map((o) => o.id); selectionChanged = false; cascade.value = null; error.value = ''; void refreshPreview()
  }
  const toggleConfirm = (kind: string) => { confirm.value = toggleIn(confirm.value, kind) }

  const headOp = (opId: string) => detail.value?.current.ops.find((o) => o.id === opId)
  const draftConflicts = computed<DraftConflict[]>(() => !detail.value ? [] : Object.entries(drafts.value).flatMap(([opId, draft]) => {
    if (!draft.target) return []
    const op = headOp(opId); if (op && sameTarget(draft.target, targetOf(op))) return []
    const originalLabel = draft.label ?? opId, currentLabel = op ? opLabel(op) : 'removed'
    return [{ opId, originalLabel, currentLabel, reason: !op ? 'removed from this revision' : !sameTargetKind(draft.target, targetOf(op)) ? `changed from ${originalLabel} to ${currentLabel}` : 'target tracks changed', text: formatDraftText(draft, detail.value) }]
  }))
  const conflictByOp = computed(() => new Map(draftConflicts.value.map((c) => [c.opId, c])))
  const isConflicted = (opId: string) => conflictByOp.value.has(opId)

  const values = (op: TagOp, trackId: number) => (isConflicted(op.id) ? undefined : drafts.value[op.id]?.tracks[trackId]) ?? op.tracks.find((t) => t.track_id === trackId)?.values ?? []
  const tracksOf = (op: TagOp) => isConflicted(op.id) ? op.tracks : op.tracks.filter((t) => !(drafts.value[op.id]?.dropped ?? []).includes(t.track_id))
  const everyTrack = (op: CoverOp) => (isConflicted(op.id) ? undefined : drafts.value[op.id]?.every_track) ?? !!op.every_track
  const draftFor = (opId: string): Draft => drafts.value[opId] ?? (() => { const op = headOp(opId); return { target: op ? targetOf(op) : undefined, label: op ? opLabel(op) : opId, tracks: {}, dropped: [] } })()
  function discard(opId?: string) {
    if (opId === undefined) drafts.value = {}; else { const { [opId]: _, ...r } = drafts.value; drafts.value = r }
    if (!Object.keys(drafts.value).length && detail.value) headSeen.value = detail.value.head
  }
  function prune(opId: string) {
    const d = drafts.value[opId], op = headOp(opId); if (!d || !op || isConflicted(opId) || savingReview === reviewSeq) return
    const unchanged = op.type === 'cover' ? d.every_track === undefined || d.every_track === !!op.every_track
      : !d.dropped.length && Object.entries(d.tracks).every(([t, v]) => sameList(v, op.tracks.find((x) => x.track_id === Number(t))?.values ?? []))
    if (unchanged) discard(opId)
  }
  function setValues(opId: string, trackIds: number[], nextVals: string[]) {
    if (isConflicted(opId)) return
    const d = draftFor(opId), tracks = { ...d.tracks }; for (const t of trackIds) tracks[t] = [...nextVals]
    drafts.value = { ...drafts.value, [opId]: { ...d, tracks } }; prune(opId)
  }
  const dropTrack = (opId: string, trackId: number) => { if (!isConflicted(opId)) { const d = draftFor(opId); drafts.value = { ...drafts.value, [opId]: { ...d, dropped: [...new Set([...d.dropped, trackId])] } } } }
  const setEveryTrack = (opId: string, on: boolean) => { if (!isConflicted(opId)) { drafts.value = { ...drafts.value, [opId]: { ...draftFor(opId), every_track: on } }; prune(opId) } }

  const revisionOps = (): RevisionOp[] => Object.entries(drafts.value).flatMap<RevisionOp>(([opId, d]) => {
    const op = headOp(opId); if (!op || isConflicted(opId)) return []
    if (op.type === 'cover') return d.every_track !== undefined && d.every_track !== !!op.every_track ? [{ id: opId, every_track: d.every_track }] : []
    const tracks = op.tracks.filter((t) => !d.dropped.includes(t.track_id)).map((t) => ({ track_id: t.track_id, values: typed(d.tracks[t.track_id] ?? t.values) }))
    return d.dropped.length || tracks.some((t) => !sameList(t.values, op.tracks.find((x) => x.track_id === t.track_id)!.values)) ? [{ id: opId, tracks }] : []
  })
  const dirty = computed(() => revisionOps().length > 0 || draftConflicts.value.length > 0)
  const hasValueDrafts = computed(() => Object.keys(drafts.value).length > 0), hasReplyDraft = computed(() => replyDraft.value.trim().length > 0)
  const hasDeclineDraft = computed(() => declineReason.value.trim().length > 0), hasUnsaved = computed(() => hasValueDrafts.value || hasReplyDraft.value || hasDeclineDraft.value)

  async function saveValues(): Promise<boolean> {
    const d = detail.value, ops = revisionOps(); if (!d || !ops.length || draftConflicts.value.length) return false
    const seq = reviewSeq; savingReview = seq
    const parentRevision = headSeen.value || d.head, savedRevision = parentRevision + 1
    const submittedById = new Map(ops.map((op) => [op.id, op])), submittedTargets = new Map(ops.map((op) => [op.id, drafts.value[op.id]?.target]))
    const sent = Object.fromEntries(ops.map((op) => [op.id, JSON.stringify(drafts.value[op.id])]))
    busy.value = true; error.value = ''; notice.value = ''
    try {
      const answer = await post<ProposalDetail>(`/api/inbox/proposals/${d.id}/revisions`, { parent_revision: parentRevision, ops })
      if (seq !== reviewSeq) return true
      const remaining: Record<string, Draft> = {}
      for (const [id, draft] of Object.entries(drafts.value)) {
        if (sent[id] === JSON.stringify(draft)) continue
        const sub = submittedById.get(id), subT = submittedTargets.get(id)
        if (sub?.tracks && draft.target?.type === 'tag' && subT && sameTarget(draft.target, subT)) {
          const savedIds = sub.tracks.map((t) => t.track_id).sort((a, b) => a - b), valid = new Set(savedIds)
          remaining[id] = { ...draft, target: { ...draft.target, track_ids: savedIds }, dropped: draft.dropped.filter((tid) => valid.has(tid)) }
        } else remaining[id] = draft
      }
      drafts.value = remaining; headSeen.value = savedRevision; notice.value = `Saved as revision ${savedRevision}. Nothing in the library changed.`
      if (!isStaleDetail(answer, detail.value)) { ++detailSeq; take(answer, answer.head === savedRevision) }
      return true
    } catch (err) {
      if (seq !== reviewSeq) return false
      const code = errorCode(err instanceof ApiError ? err.body : undefined)
      error.value = code === 'stale_revision' ? 'The proposal changed while you edited. Your values are kept; check the new revision, then save again.' : errorText(err)
      if (code === 'stale_revision' || code === 'decided_op') await loadDetail(); return false
    } finally { if (savingReview === seq) savingReview = null; busy.value = false }
  }
  const rebase = () => { if (!detail.value || draftConflicts.value.length) return false; headSeen.value = detail.value.head; notice.value = ''; return true }

  const current = computed(() => (detail.value ? keyOf(detail.value.head, selected.value) : ''))
  const currentSelection = computed(() => (selectionKey.value === current.value ? selection.value : null))
  const preview = computed(() => (!previewing.value && !detailRefreshing.value && !detailError.value && !currentSelection.value?.refusal ? (currentSelection.value?.preview ?? null) : null))
  const shown = computed(() => (detail.value ? selected.value.filter((o) => !held(detail.value!, o)) : []))
  const warnings = computed<Warning[]>(() => preview.value?.warnings ?? []), confirmed = computed(() => warnings.value.every((w) => confirm.value.includes(w.kind)))
  const reviewPreview = (digest: string) => { if (!dirty.value && preview.value?.digest === digest) { reviewedDigests.set(opsKeyOf(selected.value), digest); lastDigest = digest; reviewRequired.value = false } }
  const canAccept = computed(() => !!detail.value && detail.value.state !== 'withdrawn' && shown.value.length > 0 && !!preview.value && !reviewRequired.value && confirmed.value && !dirty.value && !busy.value)
  const pendingSelected = computed(() => (detail.value ? selected.value.filter((o) => detail.value!.ops.find((x) => x.id === o)?.decision === 'pending') : []))
  const writes = computed(() => (shown.value.length > 0 && preview.value ? { fields: shown.value.length, ...previewCounts(preview.value) } : null))

  function refused(err: unknown, submittedKey: string) {
    if (!(err instanceof ApiError) || err.status >= 500) {
      error.value = `${errorText(err)}. It may have gone through; press Accept again to retry the same request, which runs at most once.`; void loadDetail(); return
    }
    attempt = null
    const body = err.body as { preview?: Preview; confirm?: Warning[]; refusal?: Refusal } | undefined, code = errorCode(body)
    if (code === 'preview_changed' && body?.preview) {
      if (submittedKey !== current.value) return void refreshPreview()
      ++previewSeq; previewing.value = false; setSelection({ preview: body.preview, refusal: null, missing: body.preview.warnings.map((w) => w.kind) }, submittedKey, opsKeyOf(selected.value))
      reviewRequired.value = true; confirm.value = []; return
    }
    if (code === 'confirm' && submittedKey === current.value && selection.value?.preview) {
      const extra = (body?.confirm ?? []).filter((w) => !warnings.value.some((x) => x.kind === w.kind))
      selection.value = { ...selection.value, preview: { ...selection.value.preview, warnings: [...selection.value.preview.warnings, ...extra] }, missing: (body?.confirm ?? []).map((w) => w.kind) }
      confirm.value = confirm.value.filter((k) => !selection.value?.missing.includes(k)); error.value = 'Confirm each warning before you accept.'; return
    }
    if (err.status === 422) {
      if (code === 'unchanged') { clearSelection(true); error.value = err.message; void loadDetail(); return }
      if (submittedKey === current.value) { ++previewSeq; previewing.value = false; setSelection({ preview: null, refusal: body?.refusal ?? { reason: code, error: err.message }, missing: [] }, submittedKey, opsKeyOf(selected.value)) }
      return
    }
    error.value = code === 'stale_revision' ? 'The proposal has a new revision. It shows now; check it before you accept.'
      : code === 'decided_op' ? 'Someone already decided one of the selected fields. The proposal shows its current state.' : err.message
    if (code === 'stale_revision' || code === 'decided_op' || code === 'stale_base') { clearSelection(true); void loadDetail() }
  }

  async function accept(): Promise<boolean> {
    const d = detail.value, prev = selection.value?.preview; if (!d || !prev || !canAccept.value) return false
    const seq = reviewSeq, body = { revision: d.head, ops: sorted(selected.value), digest: prev.digest, confirm: sorted(confirm.value) }, key = JSON.stringify(body)
    if (attempt?.key !== key) attempt = { key, id: newRequestId() }
    busy.value = true; error.value = ''; notice.value = ''
    try {
      const answer = await post<AcceptAnswer>(`/api/inbox/proposals/${d.id}/accept`, { ...body, request_id: attempt.id })
      if (seq !== reviewSeq) return true
      attempt = null; lastAccepted.value = answer; notice.value = 'Accepted. The library writes it in the background; the outcome shows below.'
      await loadDetail(); return true
    } catch (err) { if (seq === reviewSeq) refused(err, keyOf(body.revision, body.ops)); return false } finally { busy.value = false }
  }

  async function act(path: string, body: unknown, done: string): Promise<boolean> {
    const d = detail.value; if (!d) return false
    const seq = reviewSeq; busy.value = true; error.value = ''; notice.value = ''
    try { await post(`/api/inbox/proposals/${d.id}/${path}`, body); if (seq === reviewSeq) { notice.value = done; await loadDetail() }; return true }
    catch (err) {
      if (seq !== reviewSeq) return false
      const code = errorCode(err instanceof ApiError ? err.body : undefined)
      error.value = code === 'stale_revision' ? 'The proposal has a new revision. It shows now; your text is kept.' : errorText(err)
      if (code === 'stale_revision' || code === 'decided_op') await loadDetail(); return false
    } finally { busy.value = false }
  }

  const rest = computed(() => !detail.value || detail.value.state === 'withdrawn' ? []
    : detail.value.ops.filter((o) => o.decision === 'pending' && detail.value!.current.ops.some((c) => c.id === o.id) && !selected.value.includes(o.id) && !held(detail.value!, o.id)).map((o) => o.id))
  const declineTargets = computed(() => {
    const d = detail.value; if (!d || d.state === 'withdrawn') return []
    const ids = new Set(rest.value); if (!shown.value.length) for (const o of d.ops) if (held(d, o.id) && d.current.ops.some((c) => c.id === o.id)) ids.add(o.id)
    return sorted([...ids])
  })
  const declineCount = computed(() => declineTargets.value.length)
  const decline = (remaining: boolean, reason: string) => !detail.value || (!remaining && !pendingSelected.value.length) ? Promise.resolve(false)
    : act('decline', remaining ? { revision: detail.value.head, remaining: true, reason } : { revision: detail.value.head, ops: sorted(pendingSelected.value), reason }, 'Declined. Nothing in the library changed.')
  function declineRest(reason: string, snapshot?: DeclineSnapshot) {
    const d = detail.value; if (!d) return Promise.resolve(false)
    if (snapshot) return snapshot.ops.length ? act('decline', { revision: snapshot.revision, ops: sorted(snapshot.ops), reason }, 'Declined. Nothing in the library changed.') : Promise.resolve(false)
    if (!declineCount.value) return Promise.resolve(false)
    return act('decline', !shown.value.length ? { revision: d.head, remaining: true, reason } : { revision: d.head, ops: sorted(rest.value), reason }, 'Declined. Nothing in the library changed.')
  }
  const requestChanges = (body: string) => (detail.value && body.trim() ? act('request-changes', { revision: detail.value.head, comment: body }, 'Changes requested. The agent sees it on its next run.') : Promise.resolve(false))
  const comment = (body: string) => (body.trim() ? act('comments', { body }, 'Comment added.') : Promise.resolve(false))

  const byAlbum = ref<Record<number, ProposalDetail[]>>({}), albumRequests = new Map<number, number>()
  let activeAlbum: number | null = null
  async function loadAlbum(albumId: number) {
    if (!enabled.value) return
    activeAlbum = albumId
    const req = (albumRequests.get(albumId) ?? 0) + 1; albumRequests.set(albumId, req)
    try { const ans = await get<unknown>(`/api/inbox/albums/${albumId}/proposals`); if (albumRequests.get(albumId) === req && enabled.value && activeAlbum === albumId) byAlbum.value = { [albumId]: listOf<ProposalDetail>(ans, 'proposals') } } catch {}
  }
  const clearAlbum = () => { activeAlbum = null; byAlbum.value = {} }
  const refreshAlbums = () => { if (activeAlbum !== null) void loadAlbum(activeAlbum) }
  const applyHub = (e: { proposal?: number }) => { void detect(true); if (listLoaded) void refreshList(true); if (e.proposal != null && e.proposal === detailId.value) void loadDetail(true); refreshAlbums() }
  function applyLibraryChange(c: LibraryChange) {
    const d = detail.value; if ((c.state !== 'done' && c.state !== 'partial') || !d || detailId.value === null) return
    if (c.run || (c.album_id > 0 && (c.album_id === d.album.current_id || c.album_id === d.album.id)) || (!!c.folder && c.folder === d.album.folder)) void loadDetail(true)
  }
  async function reload() { await detect(true); if (!enabled.value) return; if (listLoaded) void refreshList(true); if (detailId.value !== null) void loadDetail(true); refreshAlbums() }

  return {
    enabled, info, detecting, detectError, detect, reload,
    filters, proposals, next, listLoading, listError, loadList, moreList, refreshList, retryList, setFilters,
    detail, detailLoading, detailRefreshing, detailError, detailMissing, selected, drafts, draftConflicts, conflictByOp, droppedDrafts, dismissDroppedDraft,
    replyDraft, replyAsking, declining, declineSnap, declineReason, hasValueDrafts, hasReplyDraft, hasDeclineDraft, hasUnsaved,
    selection, previewing, confirm, cascade, error, notice, busy, headSeen, lastAccepted, writes,
    open, close, loadDetail, checkFiles, toggle, selectAll, switchFields, toggleConfirm, currentSelection, preview, reviewRequired, reviewPreview,
    values, tracksOf, everyTrack, setValues, dropTrack, setEveryTrack, discard, revisionOps, dirty, saveValues, rebase,
    warnings, confirmed, canAccept, shown, accept, decline, rest, declineTargets, declineCount, declineRest, requestChanges, comment,
    byAlbum, loadAlbum, clearAlbum, applyHub, applyLibraryChange,
  }
})
