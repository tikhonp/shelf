import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'
import { nextTick } from 'vue'
import { createMemoryHistory, createRouter, RouterView } from 'vue-router'
import { setAuthHandling } from '../api/client'
import { keyColumns, keyPageForRoute } from '../lib/keys'
import PlaylistsPage from '../pages/PlaylistsPage.vue'
import { createAppRouter } from '../router'
import { endpoint, usePlaylists, type Draft, type Field, type Playlist } from '../stores/playlists'
import { Reply, stubApi } from '../testing/api'
import readOnlyFixtures from '../../../internal/modules/library/nsp/testdata/readonly.json'
import fixtures from '../../../internal/modules/library/nsp/testdata/rules.json'

const draft = (over: Partial<Draft> = {}): Draft => ({ public: true, root: { id: '', group: 'all', children: [{ id: '', field: 'genre', operator: 'is', value: 'Folk' }] }, ...over })
const file = (over: Partial<Playlist> = {}): Playlist => ({ id: 'one', name: 'Folk', filename: 'Folk.nsp', revision: 'r1', draft: draft(), original_base64: btoa(JSON.stringify(fixtures[0]!.file)), ...over })
const fields: Field[] = [{ key: 'genre', type: 'text', operators: ['is', 'contains'] }, { key: 'rating', type: 'integer', operators: ['is', 'gt'] }, { key: 'loved', type: 'boolean', operators: ['is'] }, { key: 'lastPlayed', type: 'days', operators: ['inTheLast'] }]
const page = { files: [file()], total: 1, folder: 'playlists', writable: true, fields, sorts: ['year', 'random'] }
const defer = <T = void>() => { let resolve!: (v: T) => void; return { promise: new Promise<T>(r => { resolve = r }), resolve } }
const onPost = (reply: unknown) => (_: string, init?: RequestInit) => init?.method === 'POST' ? (typeof reply === 'function' ? reply() : reply) : page
const press = (key: string, opts: KeyboardEventInit = {}) => { const e = new KeyboardEvent('keydown', { key, cancelable: true, ...opts }); document.dispatchEvent(e); return e }
const err409 = (reason: string, error = 'Changed') => new Reply(409, { reason, error })
const err422 = (error: string, errors?: { node_id?: string; field?: string; message: string }[]) => new Reply(422, { error, ...(errors ? { errors } : {}) })
const setPhone = (w = 390) => vi.stubGlobal('matchMedia', (q: string) => ({ matches: q.includes('max-width') && w <= Number(q.match(/\d+/)?.[0]), addEventListener() {}, removeEventListener() {} }))
const plRoutes = [['', 'playlists'], ['/new', 'playlist-new'], ['/:id', 'playlist']].map(([p, name]) => ({ path: '/library/playlists' + p, name, component: PlaylistsPage }))
beforeEach(() => { setActivePinia(createPinia()); setAuthHandling(() => {}, () => false) })
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })

async function open(path: string, routes: Record<string, unknown> = {}) {
  const calls = stubApi({ [endpoint]: page, [endpoint + '/one']: file(), [endpoint + '/preview']: { text: 'preview' }, '/api/library/genres': { genres: [], ready: true }, ...routes })
  const router = createRouter({ history: createMemoryHistory(), routes: plRoutes })
  await router.push('/library/playlists' + path)
  const w = mount(RouterView, { attachTo: document.body, global: { plugins: [router] } })
  await flushPromises()
  return {
    w, router, calls, store: usePlaylists(),
    click: async (s: string, flush = false) => { await w.get(s).trigger('click'); if (flush) await flushPromises() },
    set: (s: string, v: string) => w.get(s).setValue(v), has: (s: string) => w.find(s).exists(),
    txt: (s?: string) => (s ? w.get(s) : w).text(), dis: (s: string) => w.get<HTMLButtonElement>(s).element.disabled,
  }
}

test('original, private copy, conflict and cancel keep separate snapshots', async () => {
  const { store, txt } = await open('/one', { [endpoint + '/one/save']: err409('conflict') })
  expect([store.text, store.dirty]).toEqual([JSON.stringify(fixtures[0]!.file), false])
  store.draft!.sort = 'year'; expect([await store.save(), txt().includes('File changed on disk')]).toEqual([false, true])
  store.copy(); expect([store.draft!.public, store.session!.filename]).toEqual([false, 'Folk copy.nsp'])
  store.cancelCopy(); expect([store.draft!.public, store.session!.conflict, store.draft!.sort]).toEqual([true, 'conflict', 'year'])
})

test('new draft defers blank validation, prioritizes filename errors, edits rules and saves once', async () => {
  let step = 0
  const { w, store, router, calls, click, set, has, txt, dis } = await open('/new', {
    [endpoint]: onPost(() => ++step === 1 ? err422('Choose a filename.', [{ field: 'filename', message: 'Choose a filename.' }]) : file({ scan: 'queued' })),
    [endpoint + '/preview']: err422('Enter text.'),
  })
  expect([store.draft!.public, dis('.pl-bar button'), txt().includes('playlist owner')]).toEqual([false, true, false])
  vi.useFakeTimers(); await vi.advanceTimersByTimeAsync(250); vi.useRealTimers()
  expect([calls.some(c => c.url.endsWith('/preview')), store.problem]).toEqual([false, undefined])
  await click('.pl-editor .tb [aria-pressed]')
  expect([txt().includes('Complete the rules'), has('[aria-invalid=true]')]).toEqual([true, false])
  await click('.pl-editor .tb [aria-pressed]'); await set('#pl-filename', 'x'); await click('.pl-bar .sun', true)
  expect([document.activeElement?.id, w.get('#pl-filename').attributes('aria-invalid'), txt('.pl-meta .bad-text')]).toEqual(['pl-filename', 'true', 'Choose a filename.'])
  store.revert(); await nextTick(); await set('[aria-label="Field 1.1"]', 'loved')
  expect([dis('.pl-bar button'), txt().includes('playlist owner'), store.draft!.root.children[0]]).toEqual([false, true, expect.objectContaining({ field: 'loved', operator: 'is', value: true })])
  await click('[aria-label="Add rule to group 1"]'); expect(document.activeElement?.getAttribute('aria-label')).toBe('Field 1.2')
  await click('[aria-label="Remove rule 1.2"]')
  const [sort, order] = w.findAll('.pl-sort select')
  await sort!.setValue('year'); await order!.setValue('desc'); await sort!.setValue('random'); expect(store.draft!.order).toBeUndefined()
  await click('[aria-label="Add group to group 1"]'); expect(has('[aria-label="Group path"]')).toBe(true)
  store.revert(); await nextTick(); expect([store.draft!.root.children.length, txt().includes('playlist owner')]).toEqual([1, false])
  await set('.pl-meta input', 'Folk'); expect(store.session?.filename).toBe('Folk.nsp')
  await set('[aria-label="Value 1.1"]', 'Folk'); await click('.pl-bar .sun', true)
  expect([router.currentRoute.value.path, store.dirty, calls.filter(c => c.init?.method === 'POST' && c.url === endpoint).length]).toEqual(['/library/playlists/one', false, 2])
})

test('a locked file lets readers inspect nested rules without changing them', async () => {
  const locked = file({ status: 'locked', message: 'Read only', draft: draft({ root: { id: '', group: 'all', children: [draft().root] } }) })
  const { w, store, click, has, txt } = await open('/one', { [endpoint + '/one']: locked })
  await click('.pl-editor .tb [aria-pressed]')
  const link = w.get('[aria-label="Open group 1.1"]'); expect(link.element.matches(':disabled')).toBe(false); await link.trigger('click')
  expect([txt('[aria-current="location"]'), has('.pl-group :is(input, select, button)'), w.get('#pl-sort').element.matches(':disabled'), txt('.pl-group').includes('Genre is Folk')]).toEqual(['Group 1.1', false, true, true])
  await click('[aria-label="Group path"] button'); expect([w.get('.pl-group').attributes('aria-label'), store.dirty]).toEqual(['Group 1', false])
})

test('track limit parsing, depth-8 limit, 200-rule cap and scrolled conflict export focus', async () => {
  const { w, store, click, set } = await open('/one')
  for (const [v, exp, dirty] of [['1e', '1e', true], ['12', 12, true], ['', undefined, false]] as const) { await set('#pl-limit', v); expect([store.draft!.limit, store.dirty]).toEqual([exp, dirty]) }
  const controls = () => w.findAll<HTMLButtonElement>('.pl-group > .pl-line .key').map(b => b.element.disabled)
  for (let d = 1; d < 8; d++) { expect(controls()).toEqual([false, false]); await click('.pl-group > .pl-line .key:last-child') }
  expect(controls()).toEqual([false, true])
  store.load(file({ draft: draft({ root: { id: '', group: 'all', children: Array.from({ length: 200 }, () => draft().root.children[0]!) } }) })); await nextTick()
  expect(controls()).toEqual([true, true]); await click('[aria-label="Remove rule 1.1"]'); expect(controls()).toEqual([false, false])
  store.load(file()); store.session!.conflict = 'conflict'; await nextTick()
  const body = w.get('.pl-body').element
  for (let i = 0; i < 2; i++) { body.scrollTop = 500; await click('.pl-bar button:last-child'); await nextTick(); expect([body.scrollTop, document.activeElement?.textContent]).toEqual([0, 'Export']) }
  store.draft!.root.children[0] = { id: 'empty', field: 'genre', operator: 'is', value: '' }; await nextTick()
  await click('.pl-bar button:last-child'); await nextTick(); expect(document.activeElement?.textContent).toBe('Proposed file')
})

test('initial open errors stay visible alongside import errors and reload into empty read-only content', async () => {
  const { w, store, click, has, txt } = await open('/one', { [endpoint + '/one']: new Reply(404, { error: 'Missing file.' }) })
  const input = w.get('input[type=file]')
  Object.defineProperty(input.element, 'files', { value: [new File([new Uint8Array(102401)], 'large.nsp')] })
  await input.trigger('change'); await flushPromises()
  expect([txt('.pl-tools [role=alert]').includes('100 KiB'), txt('.pl-editor [role=alert]').includes('Missing file.')]).toEqual([true, true])
  stubApi({ [endpoint + '/one']: file({ name: 'Test', filename: 'Test.nsp', draft: undefined, status: 'oversize', message: 'Too big.', original_base64: undefined }) })
  await click('.pl-editor [role=alert] button', true)
  expect([has('[role=alertdialog]'), has('.pl-editor .tb [aria-pressed]'), store.editable, has('.pl-form'), txt().includes('Too big.'), txt().includes('Export')]).toEqual([false, false, false, false, true, false])
  stubApi({ [endpoint + '/one']: file({ name: 'Test', filename: 'Test.nsp', draft: undefined, status: 'invalid', message: 'Invalid JSON.', original_base64: '' }) })
  await store.open('one'); await nextTick()
  expect([txt().includes('Invalid JSON.'), txt().includes('Export')]).toEqual([true, true])
})

test('new creation handles 422 leave focus, 409 conflict retry and locked leave publication', async () => {
  let step = 0; const publish = defer<Playlist>()
  const { store, router, click, set, has, txt } = await open('/new', {
    [endpoint]: onPost(() => ++step === 1 ? err422('Enter text.', [{ node_id: store.draft!.root.children[0]!.id, field: 'value', message: 'Enter text.' }]) : step === 2 ? err409('conflict', 'File changed on disk.') : publish.promise),
  })
  const blocked = router.push('/library/playlists'); await flushPromises(); await click('.ask-keys .sun'); await blocked; await flushPromises()
  expect([store.dirty, router.currentRoute.value.path, document.activeElement?.getAttribute('aria-label'), txt().includes('Enter text.')]).toEqual([true, '/library/playlists/new', 'Value 1.1', true])
  await set('[aria-label="Value 1.1"]', 'Folk'); await click('.pl-bar .sun', true)
  expect([txt('.pl-bar').includes('try saving again'), txt('.pl-bar').includes('Reload'), store.draft!.root.children[0]]).toEqual([true, false, expect.objectContaining({ value: 'Folk' })])
  await set('#pl-filename', 'Folk.nsp'); expect(txt('.pl-bar').includes('try saving again')).toBe(false)
  const leaving = router.push('/library/playlists'); await flushPromises(); await click('.ask-keys .sun')
  expect([store.busy, has('[role=alertdialog] [aria-label=Close]')]).toEqual([true, false])
  press('Escape'); await nextTick(); expect(has('[role=alertdialog]')).toBe(true)
  publish.resolve(file({ scan: 'queued' })); await leaving; await flushPromises()
  expect([router.currentRoute.value.path, store.dirty, step]).toEqual(['/library/playlists', false, 3])
})

test('scan retry shows its own progress, identifies the saved file and never writes again', async () => {
  const scan = defer()
  const { store, calls, click, txt, dis } = await open('/one', { [endpoint + '/one/save']: file({ revision: 'r2', scan: 'queue_failed' }), '/api/library/scan': () => scan.promise })
  store.draft!.sort = 'year'; expect([await store.save(), store.retry]).toEqual([true, true])
  await click('.pl-bar button')
  expect([txt('.pl-bar').includes('Requesting scan…'), txt('.pl-bar').includes('Saving…'), dis('.pl-bar button')]).toEqual([true, false, true])
  await store.retryScan(); scan.resolve(); await flushPromises()
  expect([store.retry, txt('.pl-bar').includes('Scan queued.'), calls.filter(c => c.init?.method === 'POST').map(c => c.url)]).toEqual([false, true, [endpoint + '/one/save', '/api/library/scan']])
  store.draft!.sort = 'year'; await store.save(); store.blank(); await nextTick()
  expect([txt('.pl-bar').includes('Unsaved changes'), txt('.pl-warning').includes('Folk.nsp')]).toEqual([true, true])
})

test.each(['conflict', 'missing'])('scan retries preserve a %s draft and its recovery actions', async reason => {
  let saves = 0, scans = 0
  const { store, click, txt } = await open('/one', { [endpoint + '/one/save']: () => ++saves === 1 ? file({ scan: 'queue_failed' }) : err409(reason), '/api/library/scan': () => ++scans === 1 ? new Reply(503, { error: 'Offline' }) : {} })
  store.draft!.sort = 'year'; expect(await store.save()).toBe(true)
  store.draft!.sort = 'random'; expect([await store.save(), txt('.pl-warning button')]).toEqual([false, 'Retry scan'])
  await click('.pl-warning button', true); expect(txt('.pl-bar')).toContain('Offline')
  await click('.pl-warning button', true)
  expect([txt('.pl-bar').includes('Retry scan'), txt('.pl-bar').includes('Scan queued.'), txt('.pl-bar').includes('Export options'), txt('.pl-bar').includes('Reload'), store.session?.conflict, store.draft!.sort, store.dirty, saves, scans]).toEqual([false, true, true, reason === 'conflict', reason, 'random', true, 2, 2])
})

test('old previews, late reads and reloads never overwrite newer edits', async () => {
  const pending: ((v: unknown) => void)[] = []
  stubApi({ [endpoint + '/preview']: () => new Promise(r => pending.push(r)) })
  vi.useFakeTimers(); const store = usePlaylists(); store.load(file())
  for (const s of ['year', 'random']) { store.draft!.sort = s; await vi.advanceTimersByTimeAsync(210) }
  for (const [i, text] of [[1, 'new'], [0, 'old']] as const) { pending[i]!({ text }); await vi.advanceTimersByTimeAsync(1) }
  expect(store.text).toBe('new'); vi.useRealTimers()
  const late = defer<Playlist>(), reload = defer<Playlist>()
  stubApi({ [endpoint + '/one']: () => late.promise })
  const openOne = store.open('one'); await store.open('new'); store.rename('Keep this'); late.resolve(file()); await openOne
  expect(store.draft!.name).toBe('Keep this')
  stubApi({ [endpoint + '/one']: () => reload.promise })
  store.load(file()); const pendingReload = store.open('one'); store.draft!.sort = 'year'; reload.resolve(file()); await pendingReload
  expect([store.draft!.sort, store.readerError.includes('Draft changed')]).toEqual(['year', true]); store.leave()
})

test('import previews preserve local bytes, start private and export exact read-only inputs', async () => {
  const data = JSON.stringify(fixtures[0]!.file), calls = stubApi({ [endpoint + '/preview']: file({ id: '', filename: '' }) }), store = usePlaylists(), original = new File([data], 'Public.nsp')
  store.load(await store.importFile(original), original); await nextTick()
  expect([JSON.parse(String(calls[0]!.init?.body)).original_base64, store.draft!.public, store.session!.visibility, store.dirty]).toEqual([btoa(data), false, 'Public', true])
  await expect(store.importFile(new File([new Uint8Array(102401)], 'big.nsp'))).rejects.toThrow('100 KiB')
  const objectURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:playlist'), click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  try {
    store.load(file())
    store.draft!.sort = 'year'
    store.exportFile()
    expect(click).not.toHaveBeenCalled()
    for (const { status, raw } of readOnlyFixtures) {
      objectURL.mockClear(); click.mockClear(); store.load({ id: 'one', name: 'Test', filename: 'Test.nsp', status, original_base64: btoa(raw) }); store.exportFile()
      expect(click).toHaveBeenCalledOnce(); expect(await (objectURL.mock.calls[0]![0] as Blob).text()).toBe(raw)
    }
  } finally { objectURL.mockRestore(); click.mockRestore(); store.leave() }
})

test('list navigation, search state, LibraryTabs, empty/error states and pagination refresh', async () => {
  const { w, store, router, click, set, txt } = await open('')
  expect(w.findAll('[aria-label="Library view"] button').map(b => [b.text(), b.attributes('aria-pressed')])).toEqual([['Albums', 'false'], ['Playlists', 'true']])
  await w.get('input[type=search]').trigger('keydown', { key: 'ArrowDown' }); expect(store.cursor).toBe(-1)
  press('ArrowDown'); expect(store.cursor).toBe(0)
  await set('[aria-label="Search playlists"]', 'Folk'); await click('.pl-tools .sun', true)
  expect([router.currentRoute.value.name, store.draft!.public]).toEqual(['playlist-new', false])
  const back = router.push('/library/playlists'); await flushPromises(); await w.findAll('.ask-keys .key')[1]!.trigger('click'); await back; expect(store.query).toBe('Folk')
  stubApi({ [endpoint]: { ...page, files: [], total: 0 } })
  for (const [q, msg] of [['', 'No playlists here yet'], ['unknown', 'No matching playlists']] as const) {
    store.query = q; await store.list(); await nextTick(); expect(txt()).toContain(msg)
  }
  store.listError = 'Access denied'; await nextTick(); expect(txt('[role=alert]')).toContain('Access denied')
  store.page = { ...page, total: 2 }; store.listError = ''; await nextTick(); expect(txt()).toContain('Load more')
  store.query = 'new'; await nextTick(); expect([txt().includes('Load more'), store.page?.files.length]).toEqual([false, 0])
  const calls = stubApi({ [endpoint]: (url: string) => ({ ...page, total: 2, files: url.includes('offset=1') ? [file({ id: 'two' })] : page.files }) })
  store.cursor = 1; store.active = 'two'; store.scroll = 780; await store.list()
  expect([calls.map(c => c.url), store.page?.files.map(f => f.id), store.cursor, store.scroll]).toEqual([[endpoint + '?q=new&offset=0', endpoint + '?q=new&offset=1'], ['one', 'two'], 1, 780])
})

test('phone layout opens a rule, pluralizes days and returns through its group path', async () => {
  setPhone(390); const { w, click, set, has, txt } = await open('/one')
  expect([has('[aria-label="Back to playlists"] svg'), has('[aria-label="Field 1.1"]'), txt('.pl-sentence').includes('Genre is Folk')]).toEqual([true, false, true])
  await click('.pl-sentence'); expect(has('[aria-label="Field 1.1"]')).toBe(true)
  await set('[aria-label="Field 1.1"]', 'lastPlayed')
  for (const [v, text] of [['1', '1 day'], ['2', '2 days']] as const) { await set('[aria-label="Days 1.1"]', v); expect(txt('.pl-sentence')).toBe('Last played in the last ' + text) }
  await click('.pl-rule .pl-line button'); expect(has('[aria-label="Field 1.1"]')).toBe(false)
  await click('[aria-label="Add group to group 1"]'); await click('nav[aria-label="Group path"] button'); expect(w.findAll('.pl-group')).toHaveLength(1)
  await click('[aria-label="Open group 1.2"]'); expect(w.get('.pl-group').attributes('aria-label')).toBe('Group 1.2')
  await click('nav[aria-label="Group path"] button'); await click('[aria-label="Remove group 1.2"]')
  const dialog = w.get('[role=alertdialog]')
  expect([dialog.get('#' + dialog.attributes('aria-describedby')).text(), dialog.findAll('.ask-keys button').map(b => b.text())]).toEqual(['Remove this group and all its rules?', ['Cancel', 'Remove']])
  await click('.ask-keys button'); expect(has('[aria-label="Remove group 1.2"]')).toBe(true)
})

test('folder failures do not render a numeric genre input', async () => {
  const { has, txt } = await open('/new', { [endpoint]: err409('conflict', 'Check folder permissions.') })
  expect([txt().includes('Check folder permissions.'), has('[aria-label="Value 1.1"]')]).toEqual([true, false])
})

test('shortcuts, keyboard help, beforeunload protection and copy-cancel dialog', async () => {
  const appRouter = createAppRouter(createMemoryHistory())
  expect(['/library/playlists', '/library/playlists/new', '/library/playlists/one', '/library/42'].map(p => appRouter.resolve(p).name)).toEqual(['playlists', 'playlist-new', 'playlist', 'album'])
  expect([['playlists', 'playlist', 'playlist-new'].map(keyPageForRoute), keyColumns('playlists')[0]![0]!.name]).toEqual([['playlists', 'playlists', 'playlists'], 'Playlists'])
  const { w, store, click, has, txt } = await open('/one')
  const blocked = () => { const e = new Event('beforeunload', { cancelable: true }); window.dispatchEvent(e); return e.defaultPrevented }
  expect([blocked(), txt().includes('playlist owner')]).toEqual([false, false])
  store.draft!.sort = 'rating'; await nextTick(); expect([blocked(), txt().includes('playlist owner')]).toEqual([true, true])
  store.revert(); expect(blocked()).toBe(false)
  expect([press('s', { ctrlKey: true }).defaultPrevented, store.existing]).toEqual([true, true])
  await click('.pl-editor .tb [aria-pressed]'); expect(has('pre')).toBe(true)
  press('Escape'); await nextTick(); expect(has('pre')).toBe(false)
  const input = w.get<HTMLInputElement>('[aria-label="Value 1.1"]'); input.element.focus(); await input.trigger('keydown', { key: 'Escape' })
  expect([document.activeElement === input.element, store.session?.file.id]).toEqual([false, 'one'])
  const enter = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
  w.get('summary').element.dispatchEvent(enter); expect(enter.defaultPrevented).toBe(false)
  store.copy(); store.rename('Modified copy'); await nextTick(); press('Escape'); await nextTick()
  expect([txt('[role=alertdialog]').includes('Discard changes to this copy?'), w.findAll('.ask-keys button').map(b => b.text())]).toEqual([true, ['Keep copy', 'Discard']])
  await click('.ask-keys button'); expect([store.draft!.name, store.backup?.filename]).toEqual(['Modified copy', 'Folk.nsp'])
})

test.each([['queued', 'Could not sync the playlist folder.'], ['unconfigured', 'Scan in Navidrome'], ['queue_failed', 'Could not queue a scan']])('a %s save shows any warning before opening the next file', async (scan, message) => {
  const { router, store, click, txt } = await open('/one', { [endpoint + '/one/save']: file({ scan, warning: scan === 'queued' ? message : undefined }), [endpoint + '/two']: file({ id: 'two', filename: 'Jazz.nsp' }) })
  store.draft!.sort = 'year'
  const leaving = router.push('/library/playlists/two'); await flushPromises(); await click('.ask-keys .sun', true)
  expect([txt('#playlist-question').includes('Folk.nsp'), txt('#playlist-question').includes(message), document.activeElement?.textContent, router.currentRoute.value.params.id]).toEqual([true, true, 'Continue', 'one'])
  await click('.ask-keys .sun'); await leaving; await flushPromises()
  expect([store.session?.filename, store.retry]).toEqual(['Jazz.nsp', scan === 'queue_failed'])
})

test.each(['read-only', 'conflict'])('leave dialog disables Save for a %s destination', async kind => {
  const { router, store, click, dis } = await open('/one', { [endpoint]: { ...page, writable: kind !== 'read-only' } })
  store.draft!.sort = 'year'; if (kind === 'conflict') store.session!.conflict = kind
  const leaving = router.push('/library/playlists'); await flushPromises(); expect(dis('.ask-keys .sun')).toBe(true)
  await click('.ask-keys button'); await leaving; expect(store.dirty).toBe(true)
})

test.each(['A\nB', 'A\r\nB', 'A\r\nB\nC\rD'])('import opens a private draft and editing preserves line endings in %j', async value => {
  const raw = JSON.stringify({ name: value, comment: value, public: true, all: [{ is: { genre: value } }] })
  const imported = draft({ name: value, comment: value, root: { id: '', group: 'all', children: [{ id: '', field: 'genre', operator: 'is', value }] } })
  const { w, router, calls, click, txt } = await open('', { [endpoint]: onPost(file()), [endpoint + '/preview']: file({ id: '', draft: imported }) })
  const picker = w.get('input[type=file]')
  Object.defineProperty(picker.element, 'files', { value: [new File([raw], 'Imported.nsp')] })
  await picker.trigger('change'); await flushPromises()
  expect(router.currentRoute.value.name).toBe('playlist-new')
  expect(txt('.pl-meta')).toContain('Original visibility: Public')
  const fields = w.findAll<HTMLTextAreaElement>('textarea')
  expect(fields).toHaveLength(3)
  for (const field of fields) await field.setValue(field.element.value + '!')
  await click('.pl-bar .sun', true)
  const sent = JSON.parse(String(calls.find(c => c.url === endpoint && c.init?.method === 'POST')!.init!.body)).draft
  expect(sent.public).toBe(false)
  expect([sent.name, sent.comment, sent.root.children[0].value]).toEqual(Array(3).fill(value + '!'))
})

test('changing only the filename keeps preview errors visible', async () => {
  const message = 'Output exceeds 100 KiB.'
  const { store, set, txt } = await open('/new', { [endpoint + '/preview']: new Reply(413, { error: message, errors: [{ message }] }) })
  await set('[aria-label="Value 1.1"]', 'Folk')
  await store.preview()
  await set('#pl-filename', 'Other.nsp')
  expect(txt('.pl-bar')).toContain(message)
})

test.each([true, false])('correcting a rejected filename shows the draft error with one preview, early save %s', async early => {
  const message = 'Enter a positive track limit.'
  const { calls, set, click, txt, store } = await open('/new', {
    [endpoint]: onPost(err422('Choose a filename.', [{ field: 'filename', message: 'Choose a filename.' }])),
    [endpoint + '/preview']: err422(message, [{ field: 'limit', message }]),
  })
  await set('[aria-label="Value 1.1"]', 'Folk')
  await set('#pl-limit', '0')
  await set('#pl-filename', 'wrong')
  if (!early) {
    await store.preview()
    expect(txt('.pl-sort .bad-text')).toBe(message)
  }
  await click('.pl-bar .sun', true)
  expect(txt('.pl-meta .bad-text')).toBe('Choose a filename.')
  await set('#pl-filename', 'Corrected.nsp')
  expect(txt('.pl-sort .bad-text')).toBe(message)
  expect(calls.filter(c => c.url.endsWith('/preview'))).toHaveLength(1)
})

test('joining the last two lines keeps the text rule focused', async () => {
  const { w, store } = await open('/one')
  const rule = store.draft!.root.children[0]!
  if ('group' in rule) throw new Error('Expected a rule')
  rule.value = 'A\r\nB\nC'
  await nextTick()
  const field = w.get<HTMLTextAreaElement>('textarea')
  field.element.focus()
  await field.setValue('A\nB\nX\nC')
  expect(rule.value).toBe('A\r\nB\nX\r\nC')
  await field.setValue('AB\nX\nC')
  expect(rule.value).toBe('AB\nX\r\nC')
  await field.setValue('ABXC')
  expect(document.activeElement).toBe(field.element)
  expect(rule.value).toBe('ABXC')
  rule.value = 'A\rX\nB'
  await nextTick()
  await field.setValue('A\n\nB')
  expect(rule.value).toBe('A\r\n\nB')
})
