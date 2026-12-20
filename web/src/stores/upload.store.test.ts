import { flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'
import type { LibraryAlbum, LibraryIndex, UploadSession } from '../api/types'
import { Reply, stubApi } from '../testing/api'
import { useLibrary } from './library'
import { useUpload } from './upload'

const U = '/api/library/uploads'
const mkFile = (name: string, bytes = 64) => new File([new Uint8Array(bytes)], name)
const okChunk = { index: 0, received: 64, size: 64, complete: true, received_bytes: 64, total_bytes: 64 }
const idxEvt = (over: Partial<LibraryIndex> = {}): LibraryIndex => ({ indexing: false, ready: true, albums: 1, tracks: 1, read: 1, error: '', upload_dir: 'uploads', ...over })
const mkAlbum = (over: Partial<LibraryAlbum> = {}): LibraryAlbum => ({
  id: 42, folder: 'uploads/Album', title: 'Album', artist: 'A', year: 2020, tracks: 1, quality: 'FLAC',
  duration: 60, size: 64, added_at: '', navidrome_id: 'n1', has_mbid: false, lamp: false, issues: [], source: { id: 'upload', name: 'Upload' }, ...over,
})
const mkSession = (over: Partial<UploadSession> = {}): UploadSession => ({
  id: 's1', state: 'uploading', folder: 'uploads/Album', folder_name: 'Album', archive: false, chunk_bytes: 8 * 1024 * 1024,
  files: [{ index: 0, source_path: '01.flac', dest_path: '01.flac', size: 64, received: 0, audio: true }],
  skipped: [], warnings: [], audio_files: 1, total_bytes: 64, received_bytes: 0, ...over,
})
const doneSess = (id: string, over: Partial<UploadSession> = {}) => mkSession({ id, state: 'done', files: [], received_bytes: 64, ...over })
const pick = (s: ReturnType<typeof useUpload>, ...items: (string | [string, number])[]) =>
  s.pickEntries(items.map((x) => { const [path, n] = Array.isArray(x) ? x : [x, 64]; return { file: mkFile(path.split('/').pop()!, n), path } }))
const routes = (over: Record<string, unknown> = {}) => ({
  [`${U}/check`]: { ok: true, folder: 'uploads/Album' }, '/api/library/albums': { albums: [], total: 0, limit: 100, offset: 0 },
  '/api/library/filters': { albums: 1, issues: 0, no_mbid: 1, kinds: [], folders: [], sources: [], no_source: 0, types: [] },
  '/api/library/index': idxEvt(), ...over,
})

beforeEach(() => setActivePinia(createPinia()))
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })

test('413 fallback, 409 offset resync, 0-byte sidecar count, finish, and index event resolution', async () => {
  const big = mkFile('01.flac', 2 * 1024 * 1024 + 100), empty = new File([], 'notes.txt')
  let got413 = false, got409 = false, received = 0
  const files = [{ index: 0, source_path: '01.flac', dest_path: '01.flac', size: big.size, received: 0, audio: true }, { index: 1, source_path: 'notes.txt', dest_path: 'notes.txt', size: 0, received: 0, audio: false }]
  const calls = stubApi(routes({
    [`${U}/s1/files/0`]: (url: string, init?: RequestInit) => {
      const body = init?.body as Blob, offset = Number(new URL(url, 'http://x').searchParams.get('offset'))
      if (!got413 && body.size > 1024 * 1024) { got413 = true; return new Reply(413, { error: 'too large' }) }
      if (!got409 && offset === 0) { got409 = true; received = 512 * 1024; return new Reply(409, { error: 'offset', reason: 'offset', received }) }
      if (offset !== received) return new Reply(409, { error: 'offset', reason: 'offset', received })
      received += body.size
      return { index: 0, received, size: big.size, complete: received === big.size, received_bytes: received, total_bytes: big.size }
    },
    [`${U}/s1/files/1`]: () => ({ index: 1, received: 0, size: 0, complete: true, received_bytes: big.size, total_bytes: big.size }),
    [`${U}/s1/finish`]: () => doneSess('s1', { files: files.map((f) => ({ ...f, received: f.size })), total_bytes: big.size, received_bytes: big.size, indexed: false, indexing: true }),
    [`${U}/s1`]: () => doneSess('s1', { total_bytes: big.size, received_bytes: big.size, indexed: true, albums: [mkAlbum({ id: 42 })] }),
    [U]: () => new Reply(201, mkSession({ files, total_bytes: big.size })),
  }))

  const store = useUpload(), observed: number[] = []
  store.$subscribe(() => { observed.push(store.filesDone) })
  store.pickEntries([{ file: big, path: 'Big/01.flac' }, { file: empty, path: 'Big/notes.txt' }])
  await flushPromises(); expect(store.canStart).toBe(true)

  await store.start()
  expect({ got413, got409, received, phase: store.phase, total: store.filesTotal, done: store.filesDone })
    .toEqual({ got413: true, got409: true, received: big.size, phase: 'indexing', total: 2, done: 2 })
  expect(Math.max(...observed)).toBeLessThanOrEqual(2)

  store.onIndexEvent(idxEvt()); await flushPromises()
  expect(store.phase).toBe('done'); expect(store.albums.map((a) => a.id)).toEqual([42])
  expect(calls.some((c) => c.url.includes('/finish'))).toBe(true)

  // Final-chunk 409 offset reconciliation updates bytesSent before entering finishing.
  let resolveFin!: (v: unknown) => void
  stubApi(routes({
    [U]: () => new Reply(201, mkSession({ id: 'sync1' })),
    [`${U}/sync1/files/0`]: () => new Reply(409, { error: 'offset', reason: 'offset', received: 64 }),
    [`${U}/sync1/finish`]: () => new Promise((r) => { resolveFin = r }),
  }))
  store.reset(); pick(store, 'Sync/01.flac'); await flushPromises()
  const syncP = store.start(); await flushPromises()
  expect(store.phase).toBe('finishing'); expect(store.bytesSent).toBe(64)
  resolveFin(doneSess('sync1', { indexed: true, albums: [mkAlbum({ id: 43 })] })); await syncP
  expect(store.phase).toBe('done')
})

test('transient error retry from server offset, lost finish done recovery, and finishing polling', async () => {
  vi.useFakeTimers()
  let putCalls = 0, finPolls = 0, canceled = false
  const seenOffsets: number[] = []
  stubApi(routes({
    [`${U}/s2/files/0`]: (url: string, init?: RequestInit) => {
      const offset = Number(new URL(url, 'http://x').searchParams.get('offset')); seenOffsets.push(offset)
      if (++putCalls === 1) return new Reply(502, { error: 'gateway hiccup' })
      const received = offset + (init?.body as Blob).size
      return { index: 0, received, size: 64, complete: received === 64, received_bytes: received, total_bytes: 64 }
    },
    [`${U}/s2/finish`]: () => new Reply(502, { error: 'finish hiccup' }),
    [`${U}/s2`]: (_: string, init?: RequestInit) => init?.method === 'DELETE' ? (canceled = true, { canceled: true })
      : mkSession({ id: 's2', files: [{ index: 0, source_path: '01.flac', dest_path: '01.flac', size: 64, received: 32, audio: true }], received_bytes: 32 }),
    [`${U}/z1/files/0`]: okChunk, [`${U}/z1/finish`]: () => new Reply(502, { error: 'lost finish' }),
    [`${U}/z1`]: () => doneSess('z1', { indexed: true, albums: [mkAlbum({ id: 99 })] }),
    [`${U}/fin1`]: () => ++finPolls === 1 ? mkSession({ id: 'fin1', state: 'finishing', archive: true, files: [], received_bytes: 64 }) : doneSess('fin1', { indexed: true, albums: [mkAlbum({ id: 303 })] }),
    [U]: (_: string, init?: RequestInit) => new Reply(201, JSON.parse(String(init?.body ?? '{}')).archive
      ? mkSession({ id: 'z1', archive: true, files: [{ index: 0, source_path: 'Album.zip', dest_path: '.archive.zip', size: 64, received: 0, audio: false }] }) : mkSession({ id: 's2' })),
  }))

  const store = useUpload()
  pick(store, 'Retry/01.flac'); await vi.runAllTimersAsync(); await store.start()
  expect(store.phase).toBe('error')
  await store.start(); expect(seenOffsets).toEqual([0, 32]); expect(store.error).toBe('finish hiccup')
  await store.cancel(); expect(canceled).toBe(true); expect(store.phase).toBe('review')

  pick(store, 'Album.zip'); await vi.runAllTimersAsync(); await store.start(); expect(store.phase).toBe('error')
  await store.start(); expect(store.phase).toBe('done'); expect(store.albums.map((a) => a.id)).toEqual([99])

  store.reset(); pick(store, 'Album.zip'); store.session = mkSession({ id: 'fin1', archive: true, files: [], received_bytes: 64 }); store.phase = 'error'
  const p = store.start(); await vi.runAllTimersAsync(); await p
  expect(finPolls).toBe(2); expect(store.albums.map((a) => a.id)).toEqual([303])
})

test('terminal errors clear dead sessions and 409 exists returns to review', async () => {
  let created = 0
  stubApi(routes({
    [`${U}/sp1/files/0`]: okChunk, [`${U}/sp1/finish`]: () => new Reply(507, { error: 'Not enough free disk space', reason: 'locked' }),
    [`${U}/sp2/files/0`]: okChunk, [`${U}/sp2/finish`]: () => new Reply(502, { error: 'dropped finish' }), [`${U}/sp2`]: () => new Reply(422, { error: 'Unreadable audio file', reason: 'refused' }),
    [`${U}/sp3/files/0`]: () => new Reply(422, { error: 'Duplicate file name', reason: 'refused' }),
    [`${U}/sp4/files/0`]: () => new Reply(409, { error: 'Staged file missing', reason: 'locked' }),
    [`${U}/sp6/files/0`]: okChunk, [`${U}/sp6/finish`]: () => doneSess('sp6', { indexed: true, albums: [mkAlbum({ id: 404 })] }),
    [U]: () => (++created === 5 ? new Reply(409, { error: 'Folder already exists', reason: 'exists' }) : new Reply(201, mkSession({ id: `sp${created}` }))),
  }))

  const store = useUpload()
  pick(store, 'Space/01.flac'); await flushPromises()
  await store.start(); expect(store.phase).toBe('error'); expect(store.session).toBeNull()
  await store.start(); expect(store.session?.id).toBe('sp2')
  await store.start(); expect(store.error).toBe('Unreadable audio file'); expect(store.session).toBeNull()
  await store.start(); expect(store.error).toBe('Duplicate file name'); expect(store.session).toBeNull()
  await store.start(); expect(store.error).toBe('Staged file missing'); expect(store.session).toBeNull()
  await store.start(); expect(store.phase).toBe('review'); expect(store.checkOk).toBe(false); expect(store.checkError).toBe('Folder already exists')
  store.filesDone = store.filesTotal = 2; store.bytesSent = store.bytesTotal = 128; store.currentFile = 'old.flac'
  const restartP = store.start()
  expect([store.filesDone, store.filesTotal, store.bytesSent, store.bytesTotal, store.currentFile]).toEqual([0, 0, 0, 0, ''])
  await restartP; expect(store.phase).toBe('done'); expect(store.albums.map((a) => a.id)).toEqual([404])
})

test('cancel during in-flight create preserves session on 503 DELETE, blocks concurrent retry, and repick drops old session', async () => {
  let resolveCreate!: (v: unknown) => void, resolveDel!: (v: unknown) => void, cc1Del = 0, getCalls = 0
  const deleted: string[] = []
  stubApi(routes({
    [U]: () => new Promise((r) => { resolveCreate = r }),
    [`${U}/cc1`]: (_: string, init?: RequestInit) => {
      if (init?.method !== 'DELETE') { getCalls++; return mkSession({ id: 'cc1' }) }
      deleted.push('cc1')
      if (++cc1Del === 1) return new Reply(503, { error: 'temporarily unavailable' })
      if (cc1Del === 2) return new Promise((r) => { resolveDel = r })
      return { canceled: true }
    },
  }))

  const store = useUpload()
  pick(store, 'Cancel/01.flac'); await flushPromises()
  const startP = store.start(), cancelP = store.cancel()
  resolveCreate(mkSession({ id: 'cc1' })); await Promise.all([startP, cancelP])
  expect({ phase: store.phase, id: store.session?.id, bytesTotal: store.bytesTotal, err: store.error })
    .toEqual({ phase: 'error', id: 'cc1', bytesTotal: 64, err: 'temporarily unavailable' })

  const delP = store.cancel()
  expect(store.canceling).toBe(true)
  await store.start()
  expect(getCalls).toBe(0)
  resolveDel({ canceled: true }); await delP
  expect(store.canceling).toBe(false); expect(store.phase).toBe('review'); expect(store.session).toBeNull(); expect(store.error).toBe('')

  store.session = mkSession({ id: 'cc1' }); store.phase = 'error'
  store.filesDone = store.filesTotal = 3; store.bytesSent = store.bytesTotal = 1024; store.currentFile = 'Indexing album'
  pick(store, 'Next/01.flac'); await flushPromises()
  expect(deleted).toEqual(['cc1', 'cc1', 'cc1'])
  expect([store.filesDone, store.filesTotal, store.bytesSent, store.bytesTotal, store.currentFile]).toEqual([0, 0, 0, 0, ''])
})

test('indexing guards, failed retryIndex, stale poll isolation, live cover_names refresh, and pickDrop race', async () => {
  vi.useFakeTimers()
  let p1Polls = 0, sAPolls = 0, createIdx = 0, checkCalls = 0, failRetry = true
  let resolveSlowA!: (v: unknown) => void, resolveRetry!: (v: unknown) => void
  stubApi(routes({
    [`${U}/check`]: () => (++checkCalls, { ok: true, folder: 'uploads/Album' }),
    [`${U}/p1/files/0`]: okChunk, [`${U}/sA/files/0`]: okChunk, [`${U}/sB/files/0`]: okChunk,
    [`${U}/p1/finish`]: () => doneSess('p1', { indexed: false, indexing: false }),
    [`${U}/p1`]: () => (++p1Polls === 1 ? doneSess('p1', { indexed: false, indexing: false }) : new Reply(502, { error: 'temporary' })),
    [`${U}/sA/finish`]: () => doneSess('sA', { indexed: false, indexing: true }),
    [`${U}/sA`]: () => (++sAPolls === 1 ? new Promise((r) => { resolveSlowA = r }) : doneSess('sA', { indexed: true, albums: [mkAlbum({ id: 101 })] })),
    [`${U}/sB/finish`]: () => doneSess('sB', { indexed: false, indexing: true }),
    [`${U}/sB`]: () => doneSess('sB', { indexed: true, albums: [mkAlbum({ id: 202 })] }),
    [U]: () => new Reply(201, mkSession({ id: ['p1', 'sA', 'sB'][createIdx++]! })),
    '/api/library/index': (_: string, init?: RequestInit) => init?.method === 'POST' ? (failRetry ? new Reply(502, { error: 'index unavailable' }) : new Promise((r) => { resolveRetry = r })) : idxEvt(),
  }))

  const store = useUpload()
  pick(store, 'A/01.flac', ['A/.DS_Store', 12]); await vi.runAllTimersAsync(); await store.start()
  store.onIndexEvent(idxEvt({ albums: 0, tracks: 0, read: 0 })); await flushPromises(); expect(store.phase).toBe('indexing')
  await vi.runAllTimersAsync(); expect(store.phase).toBe('done'); expect(store.indexFailed).toBe(true)

  await store.retryIndex(); expect(store.phase).toBe('done'); expect(store.indexFailed).toBe(true); expect(store.error).toBe('index unavailable')

  store.reset(); pick(store, 'A/01.flac'); await vi.runAllTimersAsync(); await store.start()
  store.recheck(); store.onIndexEvent(idxEvt()); await flushPromises(); expect(store.albums.map((a) => a.id)).toEqual([101])

  store.reset(); pick(store, 'B/01.flac'); await vi.runAllTimersAsync(); await store.start()
  resolveSlowA(doneSess('sA', { indexed: true, albums: [mkAlbum({ id: 101 })] })); await flushPromises()
  expect(store.session?.id).toBe('sB'); expect(store.albums.map((a) => a.id)).not.toEqual([101])

  failRetry = false; store.session = doneSess('sB'); store.phase = 'done'; store.indexFailed = true
  const retryP = store.retryIndex(); store.reset(); resolveRetry({ ok: true }); await retryP
  expect(store.phase).toBe('pick'); expect(store.active).toBe(false)

  const lib = useLibrary(); lib.index = null
  pick(store, 'Late/01.flac', ['Late/art.jpg', 32]); store.setFolderName('Custom Kept Name'); expect(store.selection?.coverName).toBe('cover.jpg')
  lib.index = idxEvt({ cover_names: ['folder.*'] }); expect(store.selection?.coverName).toBe('folder.jpg'); expect(store.folderName).toBe('Custom Kept Name')
  lib.index = idxEvt({ cover_names: [] }); expect(store.selection?.coverName).toBe('')

  const before = checkCalls; store.setFolderName('Pending'); store.failSelection('Unreadable'); vi.advanceTimersByTime(300)
  expect(checkCalls).toBe(before); expect(store.checking).toBe(false); expect(store.checkError).toBe('')

  let failDrop!: (e: unknown) => void
  const delayedDt = { items: [{ webkitGetAsEntry: () => ({ isFile: false, isDirectory: true, name: 'Slow', createReader: () => ({ readEntries: (_: unknown, err: (e: unknown) => void) => { failDrop = err } }) }), getAsFile: () => null }], files: [] } as unknown as DataTransfer
  store.reset(); const dropP = store.pickDrop(delayedDt, true); pick(store, 'Album.zip')
  failDrop(new Error('Permission denied')); await dropP
  expect(store.selection?.archive).toBe(true); expect(store.selection?.error).toBe('')
})

test('expired 404 fallback waits for walk completion, paginates limit=500, and rejects failed walks', async () => {
  vi.useFakeTimers()
  const t0 = '2026-12-20T10:00:00Z', t1 = '2026-12-20T10:00:02Z', t2 = '2026-12-20T10:00:03Z', t3 = '2026-12-20T10:00:05Z'
  const album = mkAlbum({ id: 303, folder: 'uploads/Expired', title: 'Expired' }), albumUrls: string[] = []
  type IdxStep = { indexing: boolean; error: string; last_index?: string | null }
  let postReply: unknown = idxEvt({ last_index: t0 }), replies: IdxStep[] = [], fallback: IdxStep = { indexing: false, error: '', last_index: t0 }
  stubApi(routes({
    [`${U}/exp1`]: () => new Reply(404, { error: 'no such upload' }), [`${U}/init404/files/0`]: okChunk,
    [`${U}/init404/finish`]: () => doneSess('init404', { folder: 'uploads/Expired', indexed: false, indexing: false }),
    [`${U}/init404`]: () => new Reply(404, { error: 'no such upload' }),
    [U]: () => new Reply(201, mkSession({ id: 'init404', folder: 'uploads/Expired' })),
    '/api/library/index': (_: string, init?: RequestInit) => init?.method === 'POST' ? postReply : idxEvt(replies.shift() ?? fallback),
    '/api/library/albums': (url: string) => (albumUrls.push(url), url.includes('offset=1')
      ? { albums: [{ ...album, id: 304, folder: 'uploads/Expired/Bonus' }], total: 2, limit: 500, offset: 1 } : { albums: [album], total: 2, limit: 500, offset: 0 }),
  }))

  const store = useUpload()
  const runRetry = async (post: unknown, seq: IdxStep[], fb: IdxStep) => {
    albumUrls.length = 0; store.albums = []; store.session = doneSess('exp1', { folder: 'uploads/Expired' })
    store.phase = 'done'; store.indexFailed = true; postReply = post; replies = [...seq]; fallback = fb
    await store.retryIndex(); await vi.runAllTimersAsync()
  }

  await runRetry(postReply, [{ indexing: false, error: '', last_index: t0 }, { indexing: true, error: '', last_index: t0 }], { indexing: false, error: 'unreadable', last_index: t0 })
  expect(store.indexFailed).toBe(true); expect(albumUrls).toEqual([])
  await runRetry({ ok: true }, [{ indexing: false, error: '' }, { indexing: true, error: '' }], { indexing: false, error: 'unreadable' })
  expect(store.indexFailed).toBe(true); expect(albumUrls).toEqual([])

  await runRetry(idxEvt({ error: 'unreadable', last_index: t0 }), [{ indexing: false, error: 'unreadable', last_index: t0 }, { indexing: true, error: '', last_index: t0 }], { indexing: false, error: '', last_index: t1 })
  expect(store.indexFailed).toBe(false); expect(store.albums.map((a) => a.id)).toEqual([303, 304])
  expect(albumUrls.some((u) => u.includes('folder=uploads%2FExpired') && u.includes('limit=500&offset=1'))).toBe(true)

  await runRetry(idxEvt({ last_index: t1 }), [], { indexing: false, error: '', last_index: t2 })
  expect(store.indexFailed).toBe(false); expect(store.albums.map((a) => a.id)).toEqual([303, 304])

  albumUrls.length = 0; store.reset(); replies = []; fallback = { indexing: false, error: '', last_index: null }
  pick(store, 'Expired/01.flac'); await vi.runAllTimersAsync(); const p1 = store.start(); await vi.runAllTimersAsync(); await p1
  expect(store.indexFailed).toBe(true); expect(albumUrls).toEqual([])

  store.reset(); replies = [{ indexing: false, error: '', last_index: null }, { indexing: true, error: '', last_index: null }]; fallback = { indexing: false, error: '', last_index: t3 }
  pick(store, 'Expired/01.flac'); await vi.runAllTimersAsync(); const p2 = store.start(); await vi.runAllTimersAsync(); await p2
  expect(store.indexFailed).toBe(false); expect(store.albums.map((a) => a.id)).toEqual([303, 304])
})
