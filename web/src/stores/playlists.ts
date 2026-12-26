import { defineStore } from 'pinia'
import { computed, markRaw, ref, shallowRef, watch } from 'vue'
import { ApiError, errorText, get, post } from '../api/client'

export const endpoint = '/api/library/playlists'
export interface Field { key: string; type: 'text' | 'integer' | 'days' | 'boolean'; operators: string[] }
export interface Rule { id: string; field: string; operator: string; value: string | number | boolean }
export interface Group { id: string; group: 'all' | 'any'; children: (Rule | Group)[] }
export interface Draft { name?: string; comment?: string; public?: boolean; root: Group; sort?: string; order?: string; limit?: number | string }
export interface Playlist { id: string; filename: string; name: string; revision?: string; status?: string; message?: string; draft?: Draft; original_base64?: string; scan?: string; warning?: string }
export interface Notice { file: string; text: string; warning: string; scan?: 'failed' | 'pending' | 'queued' }
interface Page { files: Playlist[]; total: number; folder: string; writable: boolean; fields: Field[]; sorts: string[] }
interface Problem { node_id?: string; field?: string; message: string }
interface Snapshot { file: Playlist; draft?: Draft; filename: string; visibility: string; conflict: string; original?: File; originalText?: string; initialDraft: string; initialFilename: string; suggested: boolean }

export const labels: Record<string, string> = {
  genre: 'Genre', artist: 'Artist', album: 'Album', loved: 'Loved', year: 'Year', playCount: 'Play count', rating: 'Rating',
  lastPlayed: 'Last played', dateAdded: 'Date added', random: 'Random', is: 'is', isNot: 'is not', contains: 'contains',
  gt: 'above', lt: 'below', inTheLast: 'in the last', notInTheLast: 'not in the last',
}
let serial = 0
const decoder = new TextDecoder(), nextId = () => 'rule-' + ++serial
export const newRule = (): Rule => ({ id: nextId(), field: 'genre', operator: 'is', value: '' })
export const newGroup = (): Group => ({ id: nextId(), group: 'all', children: [newRule()] })
const incomplete = (n: Rule | Group): boolean => 'group' in n ? n.children.some(incomplete) : n.value === ''
const identify = (n: Rule | Group) => { n.id = nextId(); if ('group' in n) n.children.forEach(identify) }
const suggest = (title: string) => (title.trim().replace(/[\p{Cc}/\\]/gu, '-').replace(/^\.+/, '').trim() || 'New playlist') + '.nsp'
const originalBytes = (raw: string) => Uint8Array.from(atob(raw), c => c.charCodeAt(0))

export const usePlaylists = defineStore('playlists', () => {
  const page = shallowRef<Page>(), query = ref(''), listError = ref(''), loading = ref(false), scroll = ref(0), cursor = ref(-1), active = ref(''), readerError = ref('')
  const session = ref<Snapshot>(), backup = shallowRef<Snapshot>(), text = ref(''), notice = shallowRef<Notice>(), saving = ref(false), previewing = ref(false)
  const saveProblem = shallowRef<Problem>(), previewProblem = shallowRef<Problem>()
  const problem = computed(() => saveProblem.value ?? previewProblem.value)
  const fieldMap = computed<Record<string, Field>>(() => Object.fromEntries((page.value?.fields ?? []).map(f => [f.key, f] as const)))
  const draft = computed(() => session.value?.draft), existing = computed(() => !!session.value?.file.id), editable = computed(() => !!draft.value && !session.value?.file.status)
  const draftJson = computed(() => draft.value ? JSON.stringify(draft.value) : '')
  const modified = computed(() => !!session.value && (draftJson.value !== session.value.initialDraft || session.value.filename !== session.value.initialFilename))
  const dirty = computed(() => editable.value && (!existing.value || modified.value))
  const retry = computed(() => notice.value?.scan === 'failed' || notice.value?.scan === 'pending'), busy = computed(() => saving.value || notice.value?.scan === 'pending')
  const ac = {} as Record<'list' | 'read' | 'preview', AbortController | undefined>
  let timer: ReturnType<typeof setTimeout> | undefined, textFor = '', syncedSession: Snapshot | undefined, syncedJson = ''
  const abort = (k: keyof typeof ac) => { if (k === 'preview') clearTimeout(timer); ac[k]?.abort(); ac[k] = undefined }
  const start = (k: keyof typeof ac) => (abort(k), (ac[k] = new AbortController()).signal)
  const reset = (next?: Snapshot) => { session.value = next; backup.value = undefined; syncPreview() }

  watch(query, () => {
    // Drop the previous page before the debounced query can paginate it.
    abort('list'); cursor.value = -1; scroll.value = 0; loading.value = true; listError.value = ''
    if (page.value) page.value = { ...page.value, files: [], total: 0 }
  }, { flush: 'sync' })
  async function list(more = false) {
    const signal = start('list'), files = more ? [...(page.value?.files ?? [])] : []
    loading.value = true; listError.value = ''
    try {
      // Restore selection before replacing the list so a shorter first page cannot clamp scrollTop.
      for (;;) {
        const data = await get<Page>(`${endpoint}?${new URLSearchParams({ q: query.value.trim(), offset: String(files.length) })}`, signal)
        if (signal.aborted) return
        files.push(...data.files)
        if (!more && data.files.length && files.length < data.total && files.length <= cursor.value) continue
        page.value = { ...data, files }
        const pos = more ? -1 : files.findIndex(f => f.id === active.value); if (pos >= 0) cursor.value = pos
        return
      }
    } catch (e) { if (!signal.aborted) listError.value = errorText(e) }
    finally { if (!signal.aborted) loading.value = false }
  }
  function load(file: Playlist, original?: File, copy = false) {
    abort('read')
    const { draft: source, ...meta } = file, value = source ? JSON.parse(JSON.stringify(source)) as Draft : undefined
    const visibility = value && !meta.id ? (value.public === true ? 'Public' : value.public === false ? 'Private' : 'Unspecified') : ''
    if (value) { identify(value.root); if (!meta.id) value.public = false }
    const filename = meta.filename || suggest(value?.name ?? ''), originalText = meta.original_base64 !== undefined ? decoder.decode(originalBytes(meta.original_base64)) : undefined
    session.value = { file: markRaw(meta), filename, draft: value, original: original && markRaw(original), originalText, initialDraft: value ? JSON.stringify(value) : '', initialFilename: filename, visibility, conflict: '', suggested: !meta.filename }
    if (!copy) backup.value = undefined
    if (notice.value && (notice.value.file !== meta.filename || !meta.id)) notice.value = retry.value ? { ...notice.value, warning: '' } : undefined
    readerError.value = ''; syncPreview()
  }
  const blank = () => load({ id: '', name: '', filename: '', draft: { public: false, root: newGroup() } })
  async function open(id: string) {
    abort('read'); readerError.value = ''
    if (!id || id === 'new') return id ? blank() : reset()
    active.value = id; if (session.value?.file.id !== id) reset()
    const signal = start('read'), beforeDraft = draftJson.value, beforeName = session.value?.filename
    try {
      const file = await get<Playlist>(`${endpoint}/${encodeURIComponent(id)}`, signal)
      if (signal.aborted) return
      if (beforeDraft !== draftJson.value || beforeName !== session.value?.filename) readerError.value = 'Draft changed during reload. Your changes are still here.'
      else load(file)
    } catch (e) { if (!signal.aborted) readerError.value = errorText(e) }
  }
  async function importFile(file: File) {
    if (file.size > 102400) throw new Error('File exceeds 100 KiB.')
    const bytes = new Uint8Array(await file.arrayBuffer()); let binary = ''
    for (let i = 0; i < bytes.length; i += 8192) binary += String.fromCharCode(...bytes.subarray(i, i + 8192))
    return { ...await post<Playlist>(`${endpoint}/preview`, { original_base64: btoa(binary) }), filename: /\.nsp$/i.test(file.name) ? file.name : suggest(file.name) }
  }
  const copy = () => { const s = session.value; if (s?.draft) { backup.value = s; load({ id: '', filename: s.filename.replace(/\.nsp$/i, ' copy.nsp'), name: '', draft: s.draft }, undefined, true) } }
  const cancelCopy = () => reset(backup.value)
  const rename = (name: string) => { const s = session.value; if (!s?.draft || existing.value) return; if (name.trim()) s.draft.name = name; else delete s.draft.name; if (s.suggested) s.filename = suggest(name) }
  const revert = () => { const s = session.value; if (!s) return; s.draft = s.initialDraft ? JSON.parse(s.initialDraft) as Draft : undefined; s.filename = s.initialFilename; s.suggested = !s.file.filename; syncPreview() }
  function failed(e: unknown) {
    const body = e instanceof ApiError ? e.body as { reason?: string; errors?: Problem[] } | undefined : undefined, r = body?.reason
    let next: Problem = body?.errors?.[0] ?? { message: errorText(e), field: r === 'exists' ? 'filename' : undefined }
    if (r === 'conflict' || r === 'missing') { if (session.value?.file.id) session.value.conflict = r; else next = { field: 'filename', message: 'The playlist folder changed. Check the filename and try saving again.' } }
    return next
  }
  async function preview() {
    const signal = start('preview'), forJson = draftJson.value; syncedSession = session.value; syncedJson = forJson; previewing.value = true
    try {
      const { text: out } = await post<{ text: string }>(`${endpoint}/preview`, { draft: draft.value }, signal)
      if (!signal.aborted && draftJson.value === forJson) { text.value = out; textFor = forJson; previewProblem.value = undefined }
    } catch (e) { if (!signal.aborted && draftJson.value === forJson) previewProblem.value = failed(e) }
    finally { if (!signal.aborted) previewing.value = false }
  }
  function syncPreview() {
    abort('preview'); const s = session.value; syncedSession = s; syncedJson = draftJson.value
    text.value = textFor = ''; saveProblem.value = previewProblem.value = undefined; previewing.value = false
    if ((!dirty.value || !editable.value) && s?.originalText !== undefined) { text.value = s.originalText; textFor = syncedJson }
    // A just-added rule has no value yet. Save still validates the entire draft.
    else if (editable.value && s?.draft && !incomplete(s.draft.root)) { previewing.value = true; timer = setTimeout(preview, 200) }
  }
  watch([draftJson, session], () => { if (!saving.value && (session.value !== syncedSession || draftJson.value !== syncedJson)) syncPreview() })
  watch(() => session.value?.filename, () => { if (!saving.value && saveProblem.value?.field === 'filename') saveProblem.value = undefined })
  async function save() {
    const s = session.value; if (!s?.draft || !editable.value || busy.value || s.conflict) return false
    abort('preview'); if (dirty.value && textFor !== draftJson.value) text.value = textFor = ''
    if (syncedJson !== draftJson.value) previewProblem.value = undefined
    syncedSession = s; syncedJson = draftJson.value; previewing.value = false; saving.value = true; saveProblem.value = undefined
    try {
      const file = await post<Playlist>(s.file.id ? `${endpoint}/${s.file.id}/save` : endpoint, s.file.id ? { revision: s.file.revision, draft: s.draft } : { filename: s.filename, draft: s.draft })
      load(file); active.value = file.id
      if (file.scan !== 'unchanged') notice.value = { file: file.filename, warning: file.warning ?? '', scan: file.scan === 'queue_failed' ? 'failed' : undefined, text: 'File saved. ' + (file.scan === 'queue_failed' ? 'Could not queue a scan.' : file.scan === 'queued' ? 'Scan queued.' : 'Scan in Navidrome to import it.') }
      else if (!retry.value) notice.value = { file: file.filename, text: 'No changes to save.', warning: '' }
      void list(); return true
    } catch (e) {
      saveProblem.value = failed(e)
      // Recover export when a quick Save cancelled the first debounced preview.
      if (session.value === s && !text.value && !previewProblem.value && !saveProblem.value.node_id && !incomplete(s.draft.root)) await preview()
      return false
    } finally { saving.value = false }
  }
  async function retryScan() {
    const cur = notice.value; if (busy.value || !retry.value || !cur) return
    const set = (scan: Notice['scan'], text: string) => { notice.value = { ...(notice.value ?? cur), scan, text } }
    set('pending', 'Requesting scan…')
    try { await post('/api/library/scan'); set('queued', 'Scan queued.') }
    catch (e) { set('failed', 'File saved. Could not queue a scan. ' + errorText(e)) }
  }
  function exportFile() {
    const s = session.value; if (!s) return
    const raw = s.file.original_base64
    if (dirty.value ? !text.value || textFor !== draftJson.value : raw === undefined) return
    const blob = dirty.value ? new Blob([text.value], { type: 'application/json' }) : s.original ?? new Blob([originalBytes(raw!)])
    const a = Object.assign(document.createElement('a'), { href: URL.createObjectURL(blob), download: s.filename })
    a.click(); setTimeout(() => URL.revokeObjectURL(a.href), 1000)
  }
  const leave = () => { abort('list'); abort('read'); reset() }
  return {
    page, query, loading, listError, scroll, cursor, active, session, backup, draft, text, problem, readerError, saving, previewing, notice, fieldMap, existing, editable, modified, dirty, busy, retry,
    list, open, load, blank, copy, cancelCopy, rename, revert, preview, importFile, save, retryScan, exportFile, leave,
  }
})
