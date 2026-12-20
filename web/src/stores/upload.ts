import { defineStore } from 'pinia'
import { computed, ref, shallowRef, watch } from 'vue'
import { ApiError, del, errorText, get, post, putChunk } from '../api/client'
import type { LibraryAlbum, LibraryIndex, LibraryPage, UploadCheck, UploadChunkResult, UploadSession } from '../api/types'
import { collectDropFiles, emptySelection, type PickedEntry, type PreparedUpload, prepareSelection, validateFolderName } from '../lib/upload'
import { useLibrary } from './library'

export type UploadPhase = 'pick' | 'review' | 'uploading' | 'finishing' | 'indexing' | 'done' | 'error'

const fallbackChunkBytes = 1024 * 1024
const uploadUrl = (id: string, tail = '') => `/api/library/uploads/${encodeURIComponent(id)}${tail}`
const readLastIndex = (idx: unknown): string | null | undefined => (idx && typeof idx === 'object' && 'last_index' in idx ? ((idx as LibraryIndex).last_index ?? null) : undefined)
const sleep = (ms: number, signal?: AbortSignal) => new Promise<void>((resolve) => {
  const onAbort = () => { clearTimeout(t); resolve() }
  const t = setTimeout(() => { signal?.removeEventListener('abort', onAbort); resolve() }, ms)
  signal?.addEventListener('abort', onAbort, { once: true })
})

export const useUpload = defineStore('upload', () => {
  const open = ref(false), phase = ref<UploadPhase>('pick'), selection = shallowRef<PreparedUpload | null>(null)
  const folderName = ref(''), coverPreviewUrl = ref(''), checking = ref(false), checkError = ref(''), checkOk = ref(false), canceling = ref(false)
  const session = ref<UploadSession | null>(null), filesDone = ref(0), filesTotal = ref(0), currentFile = ref('')
  const bytesSent = ref(0), bytesTotal = ref(0), error = ref(''), albums = shallowRef<LibraryAlbum[]>([]), indexFailed = ref(false), reindexing = ref(false)

  let checkTimer: ReturnType<typeof setTimeout> | undefined, indexTimer: ReturnType<typeof setTimeout> | undefined
  let checkSeq = 0, runSeq = 0, dropSeq = 0, indexPolls = 0, indexErrors = 0, indexCheckSeq = 0
  let abortCtrl: AbortController | null = null, pendingDrop: Promise<void> | null = null
  let creating: Promise<UploadSession> | null = null, pickedEntries: PickedEntry[] | null = null
  let awaitingWalk = false, awaitingRetry = false, walkBaseline: string | null | undefined = undefined

  const active = computed(() => phase.value === 'uploading' || phase.value === 'finishing' || phase.value === 'indexing')
  const uploadDir = computed(() => useLibrary().index?.upload_dir || 'uploads')
  const coverNames = computed(() => useLibrary().index?.cover_names)
  const coverNamesKey = computed(() => (coverNames.value === undefined ? 'default' : `set:${coverNames.value.join('\0')}`))
  const canStart = computed(() => phase.value === 'review' && !!selection.value && !selection.value.error && folderName.value.trim() !== '' && !checking.value && checkOk.value && !checkError.value)

  const setPreview = (file: File | null) => {
    if (coverPreviewUrl.value && typeof URL.revokeObjectURL === 'function') URL.revokeObjectURL(coverPreviewUrl.value)
    coverPreviewUrl.value = file && typeof URL.createObjectURL === 'function' ? URL.createObjectURL(file) : ''
  }
  const clearIndexTimer = () => { if (indexTimer !== undefined) { clearTimeout(indexTimer); indexTimer = undefined } }
  const stopIndexing = () => { clearIndexTimer(); awaitingWalk = awaitingRetry = false; walkBaseline = undefined }
  const trackDrop = (p: Promise<unknown>) => {
    const d = p.then(() => {}, () => {})
    pendingDrop = d
    void d.finally(() => { if (pendingDrop === d) pendingDrop = null })
  }
  function dropActiveSession() {
    const sess = session.value; session.value = null
    if (sess && sess.state !== 'done') trackDrop(del(uploadUrl(sess.id)))
    if (creating) {
      const p = creating; creating = null
      trackDrop(p.then((s) => (s.state !== 'done' ? del(uploadUrl(s.id)) : undefined)))
    }
  }
  function clearRun() {
    runSeq++; dropSeq++; stopIndexing(); setPreview(null); dropActiveSession(); canceling.value = false
    filesDone.value = filesTotal.value = bytesSent.value = bytesTotal.value = 0
    currentFile.value = error.value = ''; albums.value = []; indexFailed.value = reindexing.value = false
  }
  function cancelFolderCheck() {
    clearTimeout(checkTimer); checkTimer = undefined; checkSeq++; checking.value = checkOk.value = false; checkError.value = ''
  }
  function refreshSelection() {
    if (!pickedEntries || !selection.value || selection.value.error) return
    const prevCover = selection.value.coverFile, next = prepareSelection(pickedEntries, coverNames.value)
    if (next.coverFile !== prevCover) setPreview(next.coverFile)
    selection.value = next
  }
  watch(coverNamesKey, () => { if (phase.value === 'review') refreshSelection() }, { flush: 'sync' })

  function reset() {
    pickedEntries = null; cancelFolderCheck(); abortCtrl?.abort(); abortCtrl = null; clearRun()
    phase.value = 'pick'; selection.value = null; folderName.value = ''
  }
  const setFolderName = (next: string) => { folderName.value = next; scheduleCheck(false) }
  function scheduleCheck(immediate: boolean) {
    clearTimeout(checkTimer); checkSeq++
    const localErr = validateFolderName(folderName.value)
    if (localErr) { checking.value = checkOk.value = false; checkError.value = localErr; return }
    checking.value = true; checkError.value = ''; checkOk.value = false
    const seq = checkSeq
    const run = async () => {
      try {
        if (pendingDrop) { await pendingDrop; if (seq !== checkSeq) return }
        const res = await get<UploadCheck>(`/api/library/uploads/check?folder=${encodeURIComponent(folderName.value.trim())}`)
        if (seq !== checkSeq) return
        checkOk.value = res.ok; checkError.value = res.ok ? '' : (res.error ?? 'Invalid folder name')
      } catch (err) {
        if (seq !== checkSeq) return
        checkOk.value = false; checkError.value = errorText(err)
      } finally { if (seq === checkSeq) checking.value = false }
    }
    if (immediate) void run()
    else checkTimer = setTimeout(() => void run(), 220)
  }

  function pickEntries(entries: PickedEntry[]) {
    if (active.value) return
    clearRun(); pickedEntries = entries
    const prepared = prepareSelection(entries, coverNames.value)
    selection.value = prepared; folderName.value = prepared.defaultFolder
    setPreview(prepared.coverFile); phase.value = 'review'
    if (!prepared.error && folderName.value.trim()) scheduleCheck(true)
    else cancelFolderCheck()
  }
  function failSelection(msg: string) {
    if (active.value) return
    pickedEntries = null; cancelFolderCheck(); clearRun()
    folderName.value = ''; selection.value = emptySelection(msg); phase.value = 'review'
  }
  async function pickDrop(dt: DataTransfer, openOnResult = false): Promise<boolean> {
    if (active.value) return false
    const seq = ++dropSeq
    try {
      const entries = await collectDropFiles(dt)
      if (active.value || seq !== dropSeq || !entries.length) return false
      pickEntries(entries); if (openOnResult) open.value = true; return true
    } catch (err) {
      if (active.value || seq !== dropSeq) return false
      failSelection(`Could not read dropped files${err instanceof Error && err.message ? `: ${err.message}` : ''}`)
      if (openOnResult) open.value = true; return true
    }
  }

  const setErr = (err: unknown) => { error.value = errorText(err); phase.value = 'error' }
  const failIndexing = () => { stopIndexing(); indexFailed.value = true; phase.value = 'done' }
  function finishIndexing(found: LibraryAlbum[]) {
    stopIndexing(); albums.value = found; indexFailed.value = false; phase.value = 'done'
    const lib = useLibrary()
    void Promise.allSettled([lib.load(), lib.loadFilters(), lib.loadIndex()])
  }
  function enterPublished(finished: UploadSession, baseline?: string | null) {
    session.value = finished; filesTotal.value = filesDone.value = finished.files.length; bytesTotal.value = bytesSent.value = finished.total_bytes
    if (finished.indexed && finished.albums?.length) { finishIndexing(finished.albums); return }
    phase.value = 'indexing'; currentFile.value = 'Indexing album'; indexPolls = indexErrors = 0; awaitingWalk = true; awaitingRetry = false; walkBaseline = baseline
    scheduleIndexPoll(450)
  }

  async function start() {
    const sel = selection.value
    if (canceling.value || !sel || sel.error || (phase.value !== 'review' && phase.value !== 'error')) return
    error.value = ''; indexFailed.value = false; abortCtrl?.abort()
    const seq = ++runSeq, ctrl = (abortCtrl = new AbortController()), finishBaseline = readLastIndex(useLibrary().index)
    dropSeq++
    const stale = () => ctrl.signal.aborted || seq !== runSeq

    try {
      let sess = session.value
      phase.value = 'uploading'
      if (sess) {
        try { const got = await get<UploadSession>(uploadUrl(sess.id), ctrl.signal); if (stale()) return; sess = got; session.value = sess }
        catch (err) {
          if (stale()) return
          if (err instanceof ApiError && err.status === 404) session.value = sess = null
          else { if (err instanceof ApiError && [409, 422, 507].includes(err.status)) session.value = null; throw err }
        }
      }
      if (!sess) {
        filesDone.value = filesTotal.value = bytesSent.value = bytesTotal.value = 0; currentFile.value = ''
        // Leave create un-aborted so canceling mid-request still obtains the session ID to delete it.
        const p = post<UploadSession>('/api/library/uploads', { folder: folderName.value.trim(), archive: sel.archive, files: sel.rawFiles })
        creating = p
        let created: UploadSession
        try { created = await p } finally { if (creating === p) creating = null }
        if (stale()) return
        sess = created; session.value = sess
      }
      while (sess.state === 'finishing') {
        phase.value = 'finishing'; currentFile.value = sess.archive ? 'Extracting archive' : 'Verifying files'
        await sleep(1000, ctrl.signal); if (stale()) return
        const got: UploadSession = await get<UploadSession>(uploadUrl(sess.id), ctrl.signal); if (stale()) return
        sess = got; session.value = sess
      }
      if (sess.state === 'done') { enterPublished(sess, finishBaseline); return }

      const bySource = new Map(sel.files.map((f) => [f.sourcePath, f.file]))
      filesTotal.value = sess.files.length; bytesTotal.value = sess.total_bytes; bytesSent.value = sess.received_bytes
      filesDone.value = sess.files.filter((sf) => sf.size > 0 && sf.received >= sf.size).length
      let chunkSize = Math.max(fallbackChunkBytes, sess.chunk_bytes || 8 * 1024 * 1024)

      for (const sf of sess.files) {
        if (stale()) return
        if (sf.size > 0 && sf.received >= sf.size) continue
        const file = bySource.get(sf.source_path)
        if (!file) { if (sf.received >= sf.size) { filesDone.value++; continue } throw new Error(`Missing local file ${sf.source_path}`) }
        currentFile.value = sf.dest_path.startsWith('.') ? sf.source_path : sf.dest_path
        let offset = sf.received
        for (;;) {
          if (stale()) return
          const slice = file.slice(offset, Math.min(sf.size, offset + chunkSize))
          try {
            const res = await putChunk<UploadChunkResult>(uploadUrl(sess.id, `/files/${sf.index}?offset=${offset}`), slice, ctrl.signal)
            if (stale()) return
            offset = sf.received = res.received; bytesSent.value = res.received_bytes
            if (offset >= sf.size) break
          } catch (err) {
            if (stale()) return
            if (err instanceof ApiError && err.status === 413 && chunkSize > fallbackChunkBytes) { chunkSize = fallbackChunkBytes; continue }
            const body = err instanceof ApiError && err.status === 409 ? (err.body as { reason?: string; received?: number } | undefined) : undefined
            if (body?.reason === 'offset' && typeof body.received === 'number') {
              offset = sf.received = body.received
              bytesSent.value = sess.files.reduce((sum, item) => sum + item.received, 0)
              if (sf.size > 0 && offset >= sf.size) break
              continue
            }
            throw err
          }
        }
        filesDone.value++
      }

      if (stale()) return
      phase.value = 'finishing'; currentFile.value = sess.archive ? 'Extracting archive' : 'Verifying files'
      const liveBaseline = readLastIndex(useLibrary().index)
      const finished = await post<UploadSession>(uploadUrl(sess.id, '/finish'), undefined, ctrl.signal)
      if (stale()) return
      enterPublished(finished, liveBaseline !== undefined ? liveBaseline : finishBaseline)
    } catch (err) {
      if (stale()) return
      const wasFinishing = phase.value === 'finishing'
      if (err instanceof ApiError) {
        const reason = (err.body as { reason?: string } | undefined)?.reason
        if (err.status === 409 && reason === 'exists') { session.value = null; phase.value = 'review'; refreshSelection(); checkOk.value = false; checkError.value = err.message; return }
        if (err.status === 404 || err.status === 507 || (err.status === 409 && reason === 'locked') || (err.status === 422 && (wasFinishing || reason === 'refused'))) session.value = null
      }
      setErr(err)
    } finally { if (abortCtrl === ctrl) abortCtrl = null }
  }

  const scheduleIndexPoll = (ms: number) => { clearIndexTimer(); indexTimer = setTimeout(() => void checkIndexed(false), ms) }
  const bumpPoll = () => (++indexPolls >= 25 ? failIndexing() : scheduleIndexPoll(Math.min(2000, 500 + indexPolls * 150)))

  async function checkIndexed(fromWalkEnd = false) {
    if (phase.value !== 'indexing' || !session.value) return
    clearIndexTimer()
    const seq = runSeq, sessId = session.value.id, reqSeq = ++indexCheckSeq
    const stalePoll = () => phase.value !== 'indexing' || seq !== runSeq || session.value?.id !== sessId || reqSeq !== indexCheckSeq
    try {
      const res = await get<UploadSession>(uploadUrl(sessId))
      if (stalePoll()) return
      indexErrors = 0; session.value = res
      if (res.indexed && res.albums?.length) { finishIndexing(res.albums); return }
      if (res.indexing) { awaitingWalk = awaitingRetry = false; scheduleIndexPoll(1000); return }
      if (res.indexed && (!awaitingRetry || fromWalkEnd)) { failIndexing(); return }
      bumpPoll()
    } catch (err) {
      if (stalePoll()) return
      if (err instanceof ApiError && err.status === 404 && session.value) {
        const folder = session.value.folder
        try {
          const idx = await get<LibraryIndex>('/api/library/index')
          if (stalePoll()) return
          if (idx.indexing) { awaitingWalk = awaitingRetry = false; scheduleIndexPoll(1000); return }
          const hasLast = idx.last_index !== undefined, hasBase = walkBaseline !== undefined && hasLast
          const advanced = hasLast && Boolean(idx.last_index) && (!hasBase || idx.last_index !== walkBaseline)
          const sawWalk = !awaitingWalk || fromWalkEnd || (hasBase && advanced)
          if (!idx.error && idx.ready !== false && sawWalk && (!hasLast || advanced)) {
            const matched: LibraryAlbum[] = []
            for (let offset = 0; ;) {
              const page = await get<LibraryPage>(`/api/library/albums?folder=${encodeURIComponent(folder)}&limit=500&offset=${offset}`)
              if (stalePoll()) return
              matched.push(...page.albums.filter((a) => a.folder === folder || a.folder.startsWith(`${folder}/`)))
              offset += page.albums.length
              if (!page.albums.length || offset >= page.total) break
            }
            if (matched.length) { finishIndexing(matched); return }
          }
          if (sawWalk && (idx.error || idx.ready !== false)) { failIndexing(); return }
          bumpPoll(); return
        } catch { if (stalePoll()) return }
      }
      if (++indexErrors >= 10) failIndexing()
      else scheduleIndexPoll(1500)
    }
  }

  function onIndexEvent(idx: LibraryIndex) {
    if (phase.value !== 'indexing') return
    if (idx.indexing) { awaitingWalk = awaitingRetry = false; return }
    if (awaitingWalk && !idx.error && walkBaseline !== undefined && idx.last_index !== undefined && idx.last_index === walkBaseline) return
    awaitingWalk = awaitingRetry = false; void checkIndexed(true)
  }
  const recheck = () => { if (phase.value === 'indexing') void checkIndexed(false) }

  async function retryIndex() {
    if (!session.value || phase.value !== 'done' || reindexing.value) return
    const seq = runSeq, sessId = session.value.id
    reindexing.value = true; error.value = ''
    try {
      const res = await post<LibraryIndex>('/api/library/index')
      if (seq !== runSeq || session.value?.id !== sessId || phase.value !== 'done') return
      indexFailed.value = false; phase.value = 'indexing'; indexPolls = indexErrors = 0; awaitingWalk = awaitingRetry = true; walkBaseline = readLastIndex(res)
      scheduleIndexPoll(500)
    } catch (err) {
      if (seq !== runSeq || session.value?.id !== sessId || phase.value !== 'done') return
      indexFailed.value = true; error.value = errorText(err)
    } finally { if (seq === runSeq && session.value?.id === sessId) reindexing.value = false }
  }

  async function cancel() {
    if (canceling.value) return
    const seq = ++runSeq, cancelBaseline = readLastIndex(useLibrary().index)
    canceling.value = true; dropSeq++
    clearIndexTimer(); abortCtrl?.abort(); abortCtrl = null
    try {
      let sess = session.value
      if (!sess && creating) {
        try {
          const created = await creating
          if (seq !== runSeq) return
          sess = session.value = created; filesTotal.value = created.files.length; bytesTotal.value = created.total_bytes; bytesSent.value = created.received_bytes
        } catch { if (seq !== runSeq) return }
      }
      if (sess && sess.state !== 'done') {
        try { await del(uploadUrl(sess.id)); if (seq !== runSeq) return }
        catch (err) {
          if (seq !== runSeq) return
          if (err instanceof ApiError && err.status === 409) {
            try {
              const latest = await get<UploadSession>(uploadUrl(sess.id)); if (seq !== runSeq) return
              if (latest.state === 'done') { enterPublished(latest, cancelBaseline); return }
              session.value = latest; setErr(err); return
            } catch (getErr) {
              if (seq !== runSeq) return
              if (!(getErr instanceof ApiError && getErr.status === 404)) { setErr(getErr); return }
            }
          } else if (!(err instanceof ApiError && err.status === 404)) { setErr(err); return }
        }
      }
      if (seq !== runSeq) return
      session.value = null; error.value = ''
      if (selection.value && !selection.value.error) { phase.value = 'review'; refreshSelection(); scheduleCheck(true) }
      else reset()
    } finally { if (seq === runSeq) canceling.value = false }
  }

  return {
    open, phase, selection, folderName, coverPreviewUrl, checking, checkError, checkOk, canceling, session,
    filesDone, filesTotal, currentFile, bytesSent, bytesTotal, error, albums, indexFailed, reindexing,
    active, uploadDir, canStart, setFolderName, pickEntries, pickDrop, failSelection, start, cancel, reset,
    onIndexEvent, recheck, retryIndex,
  }
})
