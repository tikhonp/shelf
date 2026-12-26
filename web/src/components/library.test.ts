import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'
import { nextTick } from 'vue'
import { createMemoryHistory } from 'vue-router'
import App from '../App.vue'
import type { LibraryAlbum, LibraryAlbumDetail, LibraryChange, LibraryTrack } from '../api/types'
import { createAppRouter } from '../router'
import { useLibrary } from '../stores/library'
import { download, FakeEventSource, list, Reply, source, stubApi } from '../testing/api'

function track(id: number, over: Partial<LibraryTrack> = {}): LibraryTrack {
  return {
    id, path: `rock/x/${id}.flac`, disc: 1, track: id, title: `Song ${id}`, artist: 'A', duration: 61, quality: 'FLAC 24/96', format: 'flac', size: 1, revision: `r${id}`, error: '', issues: [],
    extended: [{ key: 'UPC', values: ['123'] }], pictures: [],
    standard: [
      { key: 'TITLE', fields: ['title'], values: [`Song ${id}`] },
      { key: 'ALBUM', fields: ['album'], values: ['Blue'] },
      { key: 'GENRE', fields: ['genre'], values: id === 1 ? ['Rock'] : ['Jazz'] },
      { key: 'DATE', fields: ['recordingdate'], values: ['2006'] },
      { key: 'ORIGINALDATE', fields: ['originaldate'], values: ['1958'] },
    ],
  }
}
const row = (over: Partial<LibraryAlbum> = {}): LibraryAlbum => ({
  id: 7, folder: 'rock/x', title: 'Blue', artist: 'Joni', year: 1971, tracks: 2, quality: 'FLAC 24/96', duration: 122, size: 2, added_at: '', navidrome_id: 'n', has_mbid: false, lamp: true,
  issues: [{ kind: 'no_releasedate', fields: ['releasedate'] }, { kind: 'guide_replaygain' }], source: { id: 'qobuz', name: 'Qobuz', by: 'download', download_id: 418, at: '2026-11-03T11:05:11Z' }, ...over,
})
const detail = (over: Partial<LibraryAlbumDetail> = {}): LibraryAlbumDetail => ({ ...row(), tracks: [track(1), track(2)], stale: false, ...over })
const suggestions = {
  anchor: null, tracks: [], covers: [], notes: [{ field: 'genre', message: 'Navidrome shows the first genre.' }],
  unavailable: [{ source: 'MusicBrainz', message: "MusicBrainz doesn't answer, so its suggestions are missing." }],
  album: [{ field: 'genre', values: ['Folk'], source: 'Qobuz', sources: ['Qobuz'], confidence: 71 }],
}
const routes = (over: Record<string, unknown> = {}) => ({
  '/api/downloads': list([]),
  '/api/sources': [source('qobuz', 'Qobuz')],
  '/api/library/scan': { enabled: false },
  '/api/telegram': { enabled: false, connected: false, username: '', users: 0 },
  '/api/library/index': { indexing: false, ready: true, albums: 1, tracks: 2, read: 2, error: '' },
  '/api/library/musicbrainz': { ok: true, message: '', latency_ms: 120, checked_at: '' },
  '/api/library/filters': { albums: 1, issues: 1, no_mbid: 1, kinds: [{ name: 'no_releasedate', albums: 1 }], folders: [{ name: 'rock', albums: 1 }], sources: [{ id: 'qobuz', name: 'Qobuz', albums: 1 }], no_source: 2, types: [{ name: 'album', albums: 1 }, { name: 'ep', albums: 3 }, { name: 'none', albums: 2 }] },
  '/api/library/keys': { fields: [{ name: 'title', key: 'TITLE', multi: false }, { name: 'bpm', key: 'BPM', multi: false }, { name: 'artists', key: 'ARTISTS', multi: true }] },
  '/api/library/albums/7/suggestions': suggestions,
  '/api/library/albums/7': detail(),
  '/api/library/albums': { albums: [row()], total: 1, limit: 100, offset: 0 },
  ...over,
})

beforeEach(() => {
  localStorage.clear()
  FakeEventSource.all = []
  vi.stubGlobal('EventSource', FakeEventSource)
})
afterEach(() => vi.unstubAllGlobals())

async function at(path: string, over: Record<string, unknown> = {}) {
  const calls = stubApi(routes(over))
  const pinia = createPinia()
  setActivePinia(pinia)
  const router = createAppRouter(createMemoryHistory())
  await router.push(path)
  const w = mount(App, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await flushPromises()
  return { w, router, calls }
}
const button = (w: Awaited<ReturnType<typeof at>>['w'], name: string) => w.findAll('button').find((b) => b.text() === name || b.attributes('aria-label') === name)!
const key = async (k: string, init: KeyboardEventInit = {}) => {
  document.body.dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true, ...init }))
  await flushPromises()
}

test('the Library tab lists albums with their quality and a lamp for real issues only', async () => {
  const { w } = await at('/library', { '/api/library/albums': { albums: [row(), row({ id: 8, title: 'Hejira', lamp: false, issues: [{ kind: 'guide_replaygain' }] })], total: 2, limit: 100, offset: 0 } })
  expect(w.findAll('nav a').map((a) => a.text())).toContain('Library')
  const rows = w.findAll('.g-lib:not(.thead)')
  expect(rows[0]!.text()).toContain('Hi-Res 24/96')
  expect(rows[0]!.find('.led.iss').exists()).toBe(true)
  expect(rows[1]!.find('.led.iss').exists()).toBe(false)
  w.unmount()
})

test('the list shows each album\'s source, and the filter menu picks a source or none', async () => {
  const { w, calls } = await at('/library', { '/api/library/albums': { albums: [row(), row({ id: 8, title: 'Hejira', source: { id: '', name: '' } })], total: 2, limit: 100, offset: 0 } })
  const rows = w.findAll('.g-lib:not(.thead)')
  expect(rows[0]!.find('.lib-src').text()).toBe('Qobuz')
  expect(rows[0]!.find('.lib-src').attributes('title')).toContain('Downloaded from Qobuz')
  expect(rows[1]!.find('.lib-src').text()).toBe('—')
  await button(w, 'Filter: All albums').trigger('click')
  const menu = w.find('[role=menu]')
  expect(menu.text()).toContain('Sources')
  expect(menu.text()).toContain('No known source')
  await menu.findAll('button').find((b) => b.text().startsWith('Qobuz'))!.trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url.includes('/api/library/albums?') && c.url.includes('source=qobuz'))).toBe(true)
  expect(button(w, 'Filter: Qobuz').exists()).toBe(true)
  await button(w, 'Filter: Qobuz').trigger('click')
  await w.find('[role=menu]').findAll('button').find((b) => b.text().startsWith('No known source'))!.trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url.includes('source=none'))).toBe(true)
  w.unmount()
})

test('the filter menu lists albums by release type, and another entry leaves the type', async () => {
  const { w, calls } = await at('/library')
  await button(w, 'Filter: All albums').trigger('click')
  const menu = w.find('[role=menu]')
  const group = menu.findAll('.pop-h').map((h) => h.text())
  expect(group.slice(group.indexOf('Release type') - 1, group.indexOf('Release type') + 2)).toEqual(['Sources', 'Release type', 'Folders'])
  const entries = menu.findAll('button').map((b) => b.text())
  expect(entries).toEqual(expect.arrayContaining(['Album1', 'EP3', 'No release type2']))
  await menu.findAll('button').find((b) => b.text().startsWith('EP'))!.trigger('click')
  await flushPromises()
  expect(calls.at(-1)!.url).toContain('type=ep')
  expect(button(w, 'Filter: EP').exists()).toBe(true)
  await button(w, 'Filter: EP').trigger('click')
  expect(w.find('[role=menu]').findAll('button').find((b) => b.text().startsWith('EP'))!.attributes('aria-checked')).toBe('true')
  await w.find('[role=menu]').findAll('button').find((b) => b.text().startsWith('Qobuz'))!.trigger('click')
  await flushPromises()
  const last = calls.filter((c) => c.url.includes('/api/library/albums?')).at(-1)!.url
  expect(last).toContain('source=qobuz')
  expect(last).not.toContain('type=')
  w.unmount()
})

test('an opened album says where it came from, with links to its download and its page', async () => {
  const { w } = await at('/library/7', { '/api/library/albums/7': detail({ source: { id: 'qobuz', name: 'Qobuz', by: 'download', download_id: 418, at: '2026-11-03T11:05:11Z', link: 'https://www.qobuz.com/album/x/1' } }) })
  const from = w.find('.lib-from')
  expect(from.text()).toContain('Downloaded from Qobuz on 3\u00a0November\u00a02026')
  expect(from.find('a[href="/downloads/418"]').text()).toBe('Download 418')
  expect(from.find('a[href="https://www.qobuz.com/album/x/1"]').text()).toBe('Open on Qobuz')
  w.unmount()
})

test('an album moved out of its recorded folder says where the record has it, and an import has no download link', async () => {
  const { w } = await at('/library/7', { '/api/library/albums/7': detail({ source: { id: 'qobuz', name: 'Qobuz', by: 'import', recorded: 'qobuz/Blue' } }) })
  const from = w.find('.lib-from')
  expect(from.text()).toContain("From Qobuz, in the old bot's history")
  expect(from.text()).toContain('Recorded in qobuz/Blue')
  expect(from.find('a').exists()).toBe(false)
  w.unmount()
})

test('no match says what was searched, and Clear brings the list back', async () => {
  let empty = true
  const { w } = await at('/library', { '/api/library/albums': () => (empty ? { albums: [], total: 0, limit: 100, offset: 0 } : { albums: [row()], total: 1, limit: 100, offset: 0 }) })
  // Typing during debounce does not flash an unsearched query in the empty state before the search runs.
  useLibrary().query = 'northren'
  await nextTick()
  expect(w.text()).toContain('The music folder holds no albums.')
  await useLibrary().load()
  await flushPromises()
  expect(w.text()).toContain('NO ALBUMS')
  expect(w.text()).toContain('Nothing matches "northren".')
  empty = false
  await button(w, 'Clear filter and search').trigger('click')
  await flushPromises()
  expect(w.findAll('.g-lib:not(.thead)').length).toBe(1)
  w.unmount()
})

test.each(['desktop', 'phone'])('the %s Library keeps the album search and scroll position across a visit to Playlists', async layout => {
  const { w, router } = await (layout === 'phone' ? phoneAt : at)('/library?q=blue%20joni', {
    '/api/library/albums': { albums: Array.from({ length: 24 }, (_, i) => row({ id: i + 1 })), total: 24 },
    '/api/library/playlists': { files: [], total: 0, folder: 'playlists', writable: true, fields: [], sorts: [] },
  })
  const albumList = () => w.get<HTMLElement>('[aria-label="Albums"]').element
  albumList().scrollTop = 370
  const link = w.get(`${layout === 'phone' ? '.search-bar' : '.tb'} a[href="/library/playlists"]`)
  expect(link.text()).toBe('Playlists')
  await link.trigger('click')
  await vi.waitFor(() => expect(w.get('#playlist-title').text()).toBe('Playlists'))
  const albums = w.get('.pl-list .tb a')
  expect(albums.text()).toBe('Albums')
  await albums.trigger('click')
  await flushPromises()
  expect(router.currentRoute.value.query.q).toBe('blue joni')
  expect(w.get('#lib-t').text()).toBe('Library')
  expect(w.get<HTMLInputElement>('input[type=search]').element.value).toBe('blue joni')
  expect(albumList().scrollTop).toBe(370)
  w.unmount()
})

test('an address with ?q= fills the search and asks for it', async () => {
  const { w, router, calls } = await at('/library?q=blue%20joni')
  expect((w.find('input[type=search]').element as HTMLInputElement).value).toBe('blue joni')
  expect(calls.some((c) => c.url.includes('/api/library/albums?') && c.url.includes('q=blue+joni'))).toBe(true)
  await router.push('/library?q=hejira')
  await flushPromises()
  expect(useLibrary().query).toBe('hejira')
  expect(calls.some((c) => c.url.includes('q=hejira'))).toBe(true)
  w.unmount()
})

test('Library search submits and clears immediately, syncs ?q= across album views, and cancels debounce on unmount', async () => {
  vi.useFakeTimers()
  let w: Awaited<ReturnType<typeof at>>['w'] | null = null
  try {
    const mounted = await at('/library', { '/api/library/history': { changes: [], next: null } })
    w = mounted.w
    const { router, calls } = mounted
    const albumCalls = () => calls.filter((c) => c.url.startsWith('/api/library/albums?'))
    const searchIn = w.get('input[type="search"]')
    const startCount = albumCalls().length

    // IME Enter (keyCode 229) does not submit early.
    await searchIn.setValue('Miles')
    await searchIn.trigger('keydown', { key: 'Enter', keyCode: 229 })
    await flushPromises()
    expect(albumCalls().length).toBe(startCount)

    // Pressing Enter submits immediately without waiting for the 250ms debounce.
    await searchIn.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(albumCalls().length).toBe(startCount + 1)
    expect(albumCalls().at(-1)?.url).toContain('q=Miles')
    expect(router.currentRoute.value.query.q).toBe('Miles')

    // Advancing past the debounce window does not send a duplicate request.
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    expect(albumCalls().length).toBe(startCount + 1)

    // Opening an album, switching to Album History, and returning keeps ?q= in the address.
    await w.get('.lib-open').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.path).toBe('/library/7')
    expect(router.currentRoute.value.query.q).toBe('Miles')
    await w.get('[aria-labelledby=ld-e] .tb').findAll('button').find((b) => b.text() === 'History')!.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?view=history&q=Miles')
    await key('Escape')
    expect(router.currentRoute.value.fullPath).toBe('/library/7?q=Miles')
    await w.get('[aria-labelledby=ld-e] .tb').findAll('button').find((b) => b.text() === 'History')!.trigger('click')
    await flushPromises()
    await w.get('[aria-labelledby=ld-ah] .tb').findAll('button').find((b) => b.text() === 'History')!.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?q=Miles')
    await key('Escape')
    expect(router.currentRoute.value.fullPath).toBe('/library?q=Miles')

    // Adding a trailing space keeps the space in the input and skips a redundant reload.
    await searchIn.setValue('Miles ')
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    expect((searchIn.element as HTMLInputElement).value).toBe('Miles ')
    expect(albumCalls().length).toBe(startCount + 1)

    // Clearing via Backspace + debounce drops ?q= and reloads the unfiltered list.
    const beforeEmpty = albumCalls().length
    await searchIn.setValue('')
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    expect(router.currentRoute.value.query.q).toBeUndefined()
    expect(albumCalls().length).toBe(beforeEmpty + 1)
    expect(albumCalls().at(-1)?.url).not.toContain('q=')

    // Clicking Clear resets ?q=, reloads immediately, and keeps focus in the search input.
    await searchIn.setValue('Hejira')
    await searchIn.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(router.currentRoute.value.query.q).toBe('Hejira')
    const beforeClear = albumCalls().length
    await w.get('button[aria-label="Clear"]').trigger('click')
    await flushPromises()
    expect((searchIn.element as HTMLInputElement).value).toBe('')
    expect(router.currentRoute.value.query.q).toBeUndefined()
    expect(albumCalls().length).toBe(beforeClear + 1)
    expect(albumCalls().at(-1)?.url).not.toContain('q=')
    expect(document.activeElement).toBe(searchIn.element)
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    expect(albumCalls().length).toBe(beforeClear + 1)

    // Switching pages before the 250ms debounce fires cancels the pending search.
    const beforeLeave = albumCalls().length
    await searchIn.setValue('Coltrane')
    await router.push('/status')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    expect(albumCalls().length).toBe(beforeLeave)
    expect(useLibrary().query).toBe('')
    expect(useLibrary().appliedQuery).toBe('')
  } finally {
    w?.unmount()
    vi.useRealTimers()
  }
})

test('the first index shows its progress in place of the list', async () => {
  const { w } = await at('/library', { '/api/library/albums': { albums: [], total: 0, limit: 100, offset: 0 }, '/api/library/index': { indexing: true, ready: false, albums: 0, tracks: 0, read: 412, error: '' } })
  expect(w.text()).toContain('412')
  expect(w.text()).not.toContain('NO ALBUMS')
  w.unmount()
})

test('an opened album shows fields, a tag of one track locked, and Mixed for differing values', async () => {
  const { w } = await at('/library/7')
  expect(w.find('#lf-title').attributes('readonly')).toBeDefined()
  expect(w.find('#lf-album').attributes('readonly')).toBeUndefined()
  expect((w.find('#lf-album').element as HTMLInputElement).value).toBe('Blue')
  expect(w.find('#lf-genre').attributes('placeholder')).toBe('Mixed')
  expect(w.text()).toContain('ALL 2 TRACKS')
  w.unmount()
})

test('the Compilation switch shows Mixed with a level paddle, and pressing it stages On', async () => {
  const flagged = (id: number, on: boolean) => {
    const t = track(id)
    return { ...t, standard: [...t.standard, { key: 'COMPILATION', fields: ['compilation'], values: on ? ['1'] : [] }] }
  }
  const { w } = await at('/library/7', { '/api/library/albums/7': detail({ tracks: [flagged(1, true), flagged(2, false)] }) })
  const sw = w.find('#lf-compilation')
  expect(sw.attributes('aria-checked')).toBe('false')
  expect(sw.classes()).toContain('mixed')
  expect(sw.text()).toBe('Mixed')
  await sw.trigger('click')
  expect(w.find('#lf-compilation').attributes('aria-checked')).toBe('true')
  expect(w.find('#lf-compilation').classes()).not.toContain('mixed')
  expect(w.find('#lf-compilation').text()).toBe('On')
  w.unmount()
})

test('selecting a track narrows the edit and unlocks its tags', async () => {
  const { w } = await at('/library/7')
  await w.findAll('.g-lt .lib-open')[2]!.trigger('click')
  expect(w.text()).toContain('TRACK 02 ONLY')
  expect(w.find('#lf-title').attributes('readonly')).toBeUndefined()
  expect((w.find('#lf-title').element as HTMLInputElement).value).toBe('Song 2')
  w.unmount()
})

test('a staged edit shows its old value and a Save bar, and Revert clears both', async () => {
  const { w } = await at('/library/7')
  expect(w.find('.lib-save').exists()).toBe(false)
  await w.find('#lf-album').setValue('Blue II')
  expect(w.find('.lf-was').text()).toBe('Was Blue')
  expect(w.find('.lib-save').text()).toContain('1 CHANGE')
  await button(w, 'Revert Album').trigger('click')
  expect(w.find('.lib-save').exists()).toBe(false)
  w.unmount()
})

test('a suggestion, a note and a silent service all show, and pressing one adds a value', async () => {
  const { w } = await at('/library/7')
  expect(w.text()).toContain("MusicBrainz doesn't answer")
  expect(w.text()).toContain('Navidrome shows the first genre.')
  await w.find('.sug').trigger('click')
  expect(w.find('.lib-save').text()).toContain('1 CHANGE')
  w.unmount()
})

test('unavailable services show busy and catalog reasons directly', async () => {
  const unavailable = {
    ...suggestions,
    unavailable: [
      { source: 'MusicBrainz', message: 'MusicBrainz is busy, so its suggestions are missing.' },
      { source: 'Cover Art Archive', message: 'The Cover Art Archive is busy.' },
      { source: 'Catalog', message: 'Catalog: token expired' },
    ],
  }
  const { w } = await at('/library/7', { '/api/library/albums/7/suggestions': unavailable })
  expect(w.text()).toContain('MusicBrainz is busy, so its suggestions are missing.')
  expect(w.text()).toContain('The Cover Art Archive is busy.')
  expect(w.text()).toContain('Catalog: token expired')
  expect(w.text()).not.toContain("MusicBrainz doesn't answer")
  w.unmount()
})

// Two sources that name the album differently.
const rivals = {
  ...suggestions,
  album: [
    { field: 'album', values: ['Blue (Remastered)'], source: 'MusicBrainz', sources: ['MusicBrainz'], confidence: 90 },
    { field: 'album', values: ['Blue (2022)'], source: 'Qobuz', sources: ['Qobuz'], confidence: 70 },
  ],
}
const albumSugs = (w: Awaited<ReturnType<typeof at>>['w']) => w.findAll('[data-target=album] .sug').map((s) => s.text())

test('taking one of two suggestions folds the other into one chip, which opens, and Revert unfolds it', async () => {
  const { w } = await at('/library/7', { '/api/library/albums/7/suggestions': rivals })
  expect(albumSugs(w)).toHaveLength(2)
  await w.find('[data-target=album] .sug').trigger('click')
  expect((w.find('#lf-album').element as HTMLInputElement).value).toBe('Blue (Remastered)')
  expect(albumSugs(w)).toEqual(['1 other'])
  await button(w, 'Show 1 other suggestion for Album').trigger('click')
  expect(albumSugs(w)).toEqual([expect.stringContaining('Blue (2022)')])
  await button(w, 'Revert Album').trigger('click')
  expect(albumSugs(w)).toHaveLength(2)
  w.unmount()
})

test('typing a value no suggestion has unfolds the rivals', async () => {
  const { w } = await at('/library/7', { '/api/library/albums/7/suggestions': rivals })
  await w.find('[data-target=album] .sug').trigger('click')
  expect(albumSugs(w)).toEqual(['1 other'])
  await w.find('#lf-album').setValue('Blue II')
  expect(albumSugs(w)).toHaveLength(2)
  w.unmount()
})

test('after a Save the suggestions the server marks as rivals stay folded', async () => {
  let saved = false
  const done = {
    id: 9, kind: 'save', target: null, album_id: 7, folder: 'rock/x', title: 'Blue (Remastered)', artist: 'Joni', state: 'done', reason: '', error: '',
    undone: false, tags: 2, cover: false, tracks: 2, conflicts: [], job_id: 1, created_at: '2026-11-16T18:00:00Z', finished_at: '2026-11-16T18:00:01Z',
  }
  const remastered = (id: number) => {
    const t = track(id)
    return { ...t, revision: `s${id}`, standard: t.standard.map((k) => (k.key === 'ALBUM' ? { ...k, values: ['Blue (Remastered)'] } : k)) }
  }
  const { w } = await at('/library/7', {
    '/api/library/albums/7/suggestions': () => (saved ? { ...rivals, album: [{ ...rivals.album[1]!, rival: true }] } : rivals),
    '/api/library/albums/7/save': () => { saved = true; return { ...done, state: 'queued' } },
    '/api/library/changes/9': done,
    '/api/library/albums/7': () => (saved ? detail({ tracks: [remastered(1), remastered(2)] }) : detail()),
  })
  await w.find('[data-target=album] .sug').trigger('click')
  await button(w, 'Save').trigger('click')
  await flushPromises()
  FakeEventSource.all[0]!.emit('change', done)
  await flushPromises()
  expect((w.find('#lf-album').element as HTMLInputElement).value).toBe('Blue (Remastered)')
  expect(w.find('.lib-save').exists()).toBe(false)
  expect(albumSugs(w)).toEqual(['1 other'])
  w.unmount()
})

// MusicBrainz's credit for the album, which no file holds yet.
const credits = {
  ...suggestions,
  album: [
    { field: 'artists', values: ['Joni Mitchell', 'David Crosby'], source: 'MusicBrainz', sources: ['MusicBrainz'], confidence: 90 },
    { field: 'albumartists', values: ['Joni Mitchell'], source: 'MusicBrainz', sources: ['MusicBrainz'], confidence: 90 },
  ],
}
const withArtists = (id: number, values: string[]) => {
  const t = track(id)
  return { ...t, standard: [...t.standard, { key: 'ARTISTS', fields: ['artists'], values }] }
}

test('Artists and Album artists show with their suggestions on an album no file has them on', async () => {
  const { w } = await at('/library/7', { '/api/library/albums/7/suggestions': credits })
  const labels = w.findAll('.lib-fields .lf-l').map((l) => l.text())
  expect(labels.slice(0, 5)).toEqual(['Title', 'Artist', 'Artists', 'Album', 'Album Artist'])
  expect(labels[5]).toBe('Album artists')
  expect(w.find('#lf-artists').attributes('placeholder')).toBe('Empty')
  await w.find('[data-target=artists] .sug').trigger('click')
  expect(w.findAll('[data-target=artists] input').map((i) => (i.element as HTMLInputElement).value)).toEqual(['Joni Mitchell', 'David Crosby'])
  expect(w.find('[data-target=albumartists] .sug').text()).toContain('Joni Mitchell')
  w.unmount()
})

test('a one-value suggestion on Artists replaces the list', async () => {
  const one = { ...suggestions, album: [{ field: 'artists', values: ['Joni Mitchell'], source: 'MusicBrainz', sources: ['MusicBrainz'], confidence: 90 }] }
  const both = ['Joni Mitchell', 'Graham Nash']
  const { w } = await at('/library/7', { '/api/library/albums/7/suggestions': one, '/api/library/albums/7': detail({ tracks: [withArtists(1, both), withArtists(2, both)] }) })
  await w.find('[data-target=artists] .sug').trigger('click')
  expect(w.findAll('[data-target=artists] input').map((i) => (i.element as HTMLInputElement).value)).toEqual(['Joni Mitchell'])
  expect(w.find('[data-target=artists] .lf-was').text()).toBe('Was Joni Mitchell, Graham Nash')
  w.unmount()
})

test('Artists that differ across tracks show Mixed with no Add value, and a selected track edits its own', async () => {
  const { w } = await at('/library/7', { '/api/library/albums/7': detail({ tracks: [withArtists(1, ['Joni Mitchell']), withArtists(2, ['Joni Mitchell', 'James Taylor'])] }) })
  const artists = w.find('[data-target=artists]')
  expect(artists.find('input').attributes('placeholder')).toBe('Mixed')
  expect(artists.text()).not.toContain('Add value')
  await w.findAll('.g-lt .lib-open')[2]!.trigger('click')
  expect(w.findAll('[data-target=artists] input').map((i) => (i.element as HTMLInputElement).value)).toEqual(['Joni Mitchell', 'James Taylor'])
  expect(w.find('[data-target=artists]').text()).toContain('Add value')
  w.unmount()
})

test('a Save a file refuses names the field on its row', async () => {
  const { w } = await at('/library/7', {
    '/api/library/albums/7/save': () => new Reply(422, { error: "rock/x/1.wma: this file can't take the change: WMA files keep one value per tag", reason: 'refused', track: 1, field: 'artists' }),
  })
  await w.find('#lf-artists').setValue('Joni Mitchell')
  await w.find('[data-target=artists] .lf-add').trigger('click')
  await w.findAll('[data-target=artists] input')[1]!.setValue('David Crosby')
  await button(w, 'Save').trigger('click')
  await flushPromises()
  expect(w.find('[data-target=artists] .lf-note.refused').text()).toContain('WMA files keep one value per tag')
  expect(w.find('[data-target=genre] .lf-note.refused').exists()).toBe(false)
  w.unmount()
})

test('Release type is a list row after Compilation that offers the MusicBrainz types and keeps any typed value', async () => {
  const types = { ...suggestions, album: [{ field: 'releasetype', values: ['single', 'soundtrack'], source: 'MusicBrainz', sources: ['MusicBrainz'], confidence: 90 }] }
  const { w } = await at('/library/7', { '/api/library/albums/7/suggestions': types })
  const labels = w.findAll('.lib-fields .lf-l').map((l) => l.text())
  expect(labels.slice(labels.indexOf('Compilation'))).toEqual(['Compilation', 'Release type'])
  const row = () => w.find('[data-target=releasetype]')
  const input = row().find('#lf-releasetype')
  expect(input.attributes('list')).toBe('lf-releasetype-choices')
  const offered = row().findAll('#lf-releasetype-choices option').map((o) => o.attributes('value'))
  expect(offered.slice(0, 5)).toEqual(['album', 'single', 'ep', 'broadcast', 'other'])
  expect(offered).toContain('field recording')
  await row().find('.sug').trigger('click')
  expect(row().findAll('input').map((i) => (i.element as HTMLInputElement).value)).toEqual(['single', 'soundtrack'])
  await row().findAll('input')[1]!.setValue('bootleg')
  expect(row().findAll('input').map((i) => (i.element as HTMLInputElement).value)).toEqual(['single', 'bootleg'])
  await row().findAll('button').find((b) => b.attributes('aria-label') === 'Remove Release type value 2')!.trigger('click')
  await row().find('input').setValue('single, soundtrack')
  expect(row().findAll('input').map((i) => (i.element as HTMLInputElement).value)).toEqual(['single, soundtrack'])
  expect(row().text()).toContain('Add value')
  w.unmount()
})

test('Fix stages the date pair, and the fields show it for review', async () => {
  const { w } = await at('/library/7')
  await button(w, 'Fix').trigger('click')
  expect((w.find('#lf-releasedate').element as HTMLInputElement).value).toBe('2006')
  expect((w.find('#lf-recordingdate').element as HTMLInputElement).value).toBe('1958')
  expect(w.find('.lib-save').text()).toContain('2 CHANGES')
  w.unmount()
})

test('guide issues stay out of the album, and a reissue year has no Fix', async () => {
  const { w } = await at('/library/7', { '/api/library/albums/7': detail({ issues: [{ kind: 'reissue_year' }, { kind: 'guide_replaygain' }] }) })
  expect(w.findAll('.lib-iss').length).toBe(1)
  expect(button(w, 'Fix')).toBeUndefined()
  w.unmount()
})

test('a confirm opens as a dialog and Save anyway sends it', async () => {
  let n = 0
  const { w, calls } = await at('/library/7', {
    '/api/library/albums/7/save': () => (n++ === 0 ? new Reply(409, { error: 'c', reason: 'confirm', confirm: [{ kind: 'split', message: 'The star moves.' }] }) : { id: 1, state: 'queued' }),
  })
  await w.find('#lf-album').setValue('Blue II')
  await button(w, 'Save').trigger('click')
  await flushPromises()
  expect(w.find('[role=alertdialog]').text()).toContain('Split this album?')
  await button(w, 'Save anyway').trigger('click')
  await flushPromises()
  expect(w.find('[role=alertdialog]').exists()).toBe(false)
  expect(JSON.parse(calls.filter((c) => c.url.endsWith('/save'))[1]!.init!.body as string).confirm).toEqual(['split'])
  w.unmount()
})

test('an undo that renames an album artist asks first, and Undo anyway sends the confirm', async () => {
  const saved: LibraryChange = {
    id: 9, kind: 'save', target: null, album_id: 7, folder: 'rock/x', title: 'Blue', artist: 'Joni', state: 'done', reason: '', error: '',
    undone: false, tags: 2, cover: false, tracks: 11, conflicts: [], job_id: 1, created_at: '2026-11-04T18:00:00Z', finished_at: '2026-11-04T18:00:01Z',
  }
  let n = 0
  const { w, calls } = await at('/library', {
    '/api/library/history': { changes: [saved], next: null },
    '/api/library/changes/9/undo': () => (n++ === 0 ? new Reply(409, { error: 'c', reason: 'confirm', confirm: [{ kind: 'album_artist', message: 'The old name keeps its star.' }] }) : { ...saved, id: 10, kind: 'undo', target: 9, state: 'queued' }),
  })
  await button(w, 'History').trigger('click')
  await flushPromises()
  await button(w, 'Undo').trigger('click')
  await flushPromises()
  expect(w.find('[role=alertdialog]').text()).toContain('Rename the album artist?')
  expect(w.text()).not.toContain('confirm what')
  await button(w, 'Undo anyway').trigger('click')
  await flushPromises()
  expect(w.find('[role=alertdialog]').exists()).toBe(false)
  const undos = calls.filter((c) => c.url.endsWith('/undo'))
  expect(undos[0]!.init!.body).toBeUndefined()
  expect(JSON.parse(undos[1]!.init!.body as string).confirm).toEqual(['album_artist'])
  w.unmount()
})

test('a Save still writing shows the running pill', async () => {
  const writing: LibraryChange = {
    id: 9, kind: 'save', target: null, album_id: 7, folder: 'rock/x', title: 'Blue', artist: 'Joni', state: 'writing', reason: '', error: '',
    undone: false, tags: 2, cover: false, tracks: 2, conflicts: [], job_id: 1, created_at: '2026-11-04T18:00:00Z', finished_at: null,
  }
  const { w } = await at('/library', { '/api/library/history': { changes: [writing], next: null } })
  await button(w, 'History').trigger('click')
  await flushPromises()
  const pill = w.find('.g-lh:not(.thead) .pill')
  expect(pill.text()).toBe('Saving')
  expect(pill.classes()).toContain('run')
  w.unmount()
})

test.each([
  ['conflict', 'FILES CHANGED', 'Reload album'],
  ['locked', 'LOCKED', ''],
  ['busy', 'BUSY', 'Open the download'],
  ['verify', 'SAVE FAILED', 'Try again'],
])('a %s refusal shows its state and keeps the edit', async (reason, big, action) => {
  const { w } = await at('/library/7', { '/api/library/albums/7/save': new Reply(409, { error: 'read-back differs', reason }) })
  await w.find('#lf-album').setValue('Blue II')
  await button(w, 'Save').trigger('click')
  await flushPromises()
  expect(w.find('.not-saved').text()).toContain(big)
  if (action) expect(w.find('.not-saved').text().toLowerCase()).toContain(action.toLowerCase())
  expect((w.find('#lf-album').element as HTMLInputElement).value).toBe('Blue II')
  w.unmount()
})

test('All fields groups tags, adds a custom field to its group, and sends a key Navidrome reads to Standard', async () => {
  const { w } = await at('/library/7')
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  expect(w.findAll('.lib-h').map((h) => h.text())).toEqual(expect.arrayContaining([expect.stringContaining('Standard'), expect.stringContaining('Extended')]))
  await button(w, 'Add field').trigger('click')
  await w.find('[aria-label="New field\'s key"]').setValue('bpm')
  await w.find('[aria-label="New field\'s value"]').setValue('120')
  await w.find('form').trigger('submit')
  const headers = w.findAll('.lib-fields > *').map((n) => n.text())
  expect(headers.findIndex((t) => t.includes('BPM'))).toBeLessThan(headers.findIndex((t) => t.includes('Extended')))
  w.unmount()
})

test('a custom key that has a row goes to that row', async () => {
  const { w } = await at('/library/7')
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  await button(w, 'Add field').trigger('click')
  await w.find('[aria-label="New field\'s key"]').setValue('upc')
  await w.find('[aria-label="New field\'s value"]').setValue('999')
  await w.find('form').trigger('submit')
  expect(w.findAll('.lf.tagrow').filter((r) => r.text().includes('UPC')).length).toBe(1)
  expect((w.find('#tag-UPC').element as HTMLInputElement).value).toBe('999')
  w.unmount()
})

test('Add field with a field\'s usual key edits that field, shows its suggestions at once, and a taken one is the only edit', async () => {
  const offer = { field: 'artists', values: ['Joni Mitchell', 'James Taylor'], source: 'MusicBrainz', sources: ['MusicBrainz'], confidence: 90 }
  const { w, calls } = await at('/library/7', { '/api/library/albums/7/suggestions': { ...suggestions, album: [...suggestions.album, offer] } })
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  await button(w, 'Add field').trigger('click')
  await w.find('[aria-label="New field\'s key"]').setValue('artists')
  await w.find('[aria-label="New field\'s value"]').setValue('Joni Mitchell')
  await w.find('form').trigger('submit')
  const row = w.findAll('.lf.tagrow').find((r) => r.text().includes('ARTISTS'))!
  expect(row.text()).toContain('James Taylor')
  expect(row.text()).toContain('Add value')
  await row.find('.lf-s button').trigger('click')
  await button(w, 'Save').trigger('click')
  await flushPromises()
  const sent = calls.filter((c) => c.url === '/api/library/albums/7/save').map((c) => JSON.parse(c.init!.body as string))
  expect(sent[0].tracks[0].edits).toEqual([{ field: 'artists', values: ['Joni Mitchell', 'James Taylor'] }])
  w.unmount()
})

test('Add field with no value gives a staged empty row that Save leaves out', async () => {
  const { w } = await at('/library/7')
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  await button(w, 'Add field').trigger('click')
  await w.find('[aria-label="New field\'s key"]').setValue('studio')
  await w.find('form').trigger('submit')
  expect((w.find('#tag-STUDIO').element as HTMLInputElement).value).toBe('')
  expect(w.find('label[for=tag-STUDIO] .led.stg').exists()).toBe(true)
  expect(w.find('.lib-save').exists()).toBe(false)
  await w.find('#tag-STUDIO').setValue('Fjord')
  expect(w.find('.lib-save').text()).toContain('1 CHANGE')
  w.unmount()
})

test('without the known keys a new field does not claim Navidrome ignores it', async () => {
  const { w } = await at('/library/7', { '/api/library/keys': new Reply(500, { error: 'boom' }) })
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  await button(w, 'Add field').trigger('click')
  await w.find('[aria-label="New field\'s key"]').setValue('studio')
  await w.find('[aria-label="New field\'s value"]').setValue('Fjord')
  await w.find('form').trigger('submit')
  const nodes = w.findAll('.lib-fields > *').map((n) => n.text())
  expect(nodes.findIndex((t) => t.includes('STUDIO'))).toBeLessThan(nodes.findIndex((t) => t.includes('Extended')))
  expect(nodes[0]).toContain("Couldn't load the keys Navidrome reads")
  w.unmount()
})

test('a deleted tag stays in its row, struck through, until Revert', async () => {
  const { w } = await at('/library/7')
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  await button(w, 'Delete UPC').trigger('click')
  expect(w.find('#tag-UPC').classes()).toContain('struck')
  await button(w, 'Revert UPC').trigger('click')
  expect(w.find('#tag-UPC').classes()).not.toContain('struck')
  w.unmount()
})

test('keys act outside a field and leave typing alone', async () => {
  const { w } = await at('/library/7')
  await key('?')
  expect(w.find('[aria-labelledby=dk-t]').exists() || document.querySelector('[aria-labelledby=dk-t]')).toBeTruthy()
  await key('Escape')
  await key('i')
  expect(w.find('.lib-save').text()).toContain('2 CHANGES')
  await key(']')
  expect(w.text()).toContain('TRACK 01 ONLY')
  await key('0')
  expect(w.text()).toContain('ALL 2 TRACKS')
  await key('d', { ctrlKey: true, shiftKey: true })
  expect(w.find('.lib-save').exists()).toBe(false)
  w.unmount()
})

test('the Status page shows the Library part', async () => {
  const { w } = await at('/status')
  expect(w.text()).toContain('1 ALBUM · 2 TRACKS')
  expect(w.text()).toContain('MUSICBRAINZ ANSWERS · 120 MS')
  expect(w.find('[aria-label="Library"] .led').classes()).toContain('ok')
  w.unmount()
})

test('the Library part warns while MusicBrainz is not answering', async () => {
  const { w } = await at('/status', { '/api/library/musicbrainz': { ok: false, message: 'MusicBrainz is not answering', latency_ms: 0, checked_at: '' } })
  expect(w.text()).toContain('MUSICBRAINZ IS NOT ANSWERING')
  expect(w.text()).toContain('Editing and saving still work.')
  expect(w.find('[aria-label="Library"] .led').classes()).toContain('warn')
  w.unmount()
})

test('pasting a release into the album ID field asks for suggestions from it', async () => {
  const id = '8d2338a8-5e0e-4e3b-9f3e-6b1e4b8f6c11'
  const t = track(1)
  t.standard.push({ key: 'MUSICBRAINZ_ALBUMID', fields: ['musicbrainz_albumid'], values: [] })
  const { w, calls } = await at('/library/7', { '/api/library/albums/7': detail({ tracks: [t] }) })
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  await w.find('#tag-MUSICBRAINZ_ALBUMID').setValue(`https://musicbrainz.org/release/${id}`)
  await flushPromises()
  expect(calls.some((c) => c.url.endsWith(`/suggestions?anchor=${id}`))).toBe(true)
  w.unmount()
})

test('a release that fails to match says why', async () => {
  const anchor = { id: 'x', by: 'staged', title: 'Blue', artist: 'Joni', date: '', country: '', tracks: 12, url: '', matched: false, reason: 'The release has 12 tracks and the album 10.' }
  const { w } = await at('/library/7', { '/api/library/albums/7/suggestions': { ...suggestions, anchor } })
  expect(w.text()).toContain('The release has 12 tracks and the album 10.')
  w.unmount()
})

test('a long value opens the long-form editor, and Done stages it', async () => {
  const t = track(1)
  t.standard.push({ key: 'ALBUMARTIST', fields: ['albumartist'], values: ['x'.repeat(120)] })
  const { w } = await at('/library/7', { '/api/library/albums/7': detail({ tracks: [t] }) })
  await w.find('#lf-albumartist').trigger('click')
  await flushPromises()
  await w.find('textarea').setValue('Short')
  await button(w, 'Done').trigger('click')
  expect(w.find('.lib-save').text()).toContain('1 CHANGE')
  w.unmount()
})

test('a key does nothing behind an open dialog, and Esc closes it', async () => {
  const { w } = await at('/library/7')
  await key('c')
  expect(document.querySelector('[aria-labelledby=dc-t]')).toBeTruthy()
  await key('i')
  expect(w.find('.lib-save').exists()).toBe(false)
  await key('Escape')
  expect(document.querySelector('[aria-labelledby=dc-t]')).toBeNull()
  w.unmount()
})

test('the Open in Library link finds a finished download by its folder', async () => {
  const d = { ...download(5, { status: 'done', folder: 'rock/x' }), children: [], tracks: [], log: [] }
  const { w, router, calls } = await at('/downloads/5', { '/api/downloads/5': d })
  await button(w, 'Open in Library').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url.includes('folder=rock%2Fx'))).toBe(true)
  expect(router.currentRoute.value.path).toBe('/library/7')
  w.unmount()
})

test('a file the browser refuses plays through the transcode with seeking, and a second failure says so', async () => {
  const { w } = await at('/library/7')
  await w.findAll('.g-lt .key')[0]!.trigger('click')
  await flushPromises()
  const audio = () => w.find('audio')
  expect(audio().attributes('src')).toBe('/api/library/tracks/1/audio')
  await audio().trigger('error')
  await flushPromises()
  expect(audio().attributes('src')).toBe('/api/library/tracks/1/audio?transcode=1')
  const scrub = w.find('.lib-scrub')
  expect(scrub.attributes('disabled')).toBeUndefined()
  Object.defineProperty(audio().element, 'duration', { value: 245.4, configurable: true })
  await audio().trigger('durationchange')
  expect(scrub.attributes('max')).toBe('246')
  await scrub.setValue('42')
  expect((audio().element as HTMLAudioElement).currentTime).toBe(42)
  await audio().trigger('error')
  await flushPromises()
  expect(w.find('.lib-player').text()).toContain("THIS BROWSER CAN'T PLAY THIS FILE.")
  w.unmount()
})

test('Delete asks in a dialog, shows the delete running, and goes back to the list when it ends', async () => {
  let n = 0
  const deleted = { files: 2, bytes: 2, albums: [], forgot: 0, navidrome: 'waiting', navidrome_tracks: 0 }
  const queued = { id: 4, kind: 'delete', album_id: 7, state: 'queued', deleted, conflicts: [] }
  const { w, router, calls } = await at('/library/7', {
    '/api/library/albums/7/delete': () => (n++ === 0 ? new Reply(409, { error: 'c', reason: 'confirm', confirm: [{ kind: 'delete', message: 'This deletes 2 files.' }] }) : queued),
  })
  await button(w, 'Delete').trigger('click')
  await flushPromises()
  const dialog = w.find('[role=alertdialog]')
  expect(dialog.text()).toContain('Delete this album?')
  expect(dialog.text()).toContain('This deletes 2 files.')
  await dialog.findAll('button').find((b) => b.text() === 'Delete')!.trigger('click')
  await flushPromises()
  expect(w.find('[role=alertdialog]').exists()).toBe(false)
  expect(JSON.parse(calls.filter((c) => c.url.endsWith('/delete'))[1]!.init!.body as string).confirm).toEqual(['delete'])
  expect(w.text()).toContain('DELETING 2 FILES')
  FakeEventSource.all[0]!.emit('change', { ...queued, state: 'done' })
  await flushPromises()
  expect(router.currentRoute.value.name).toBe('library')
  w.unmount()
})

const change = (id: number, over: Partial<LibraryChange> = {}): LibraryChange => ({
  id, kind: 'save', target: null, album_id: 7, folder: 'rock/x', title: 'Blue', artist: 'Joni', state: 'done', reason: '', error: '',
  undone: false, tags: 2, cover: false, tracks: 11, conflicts: [], job_id: 1, created_at: '2026-11-04T18:00:00Z', finished_at: '2026-11-04T18:00:01Z', author: 'Tikhon', ...over,
})
const albumDownload = download(418, { status: 'done', folder: 'rock/x', author: 'Telegram @tikhon', format: 'qobuz:max', finished_at: '2026-10-12T10:00:00Z' })
// folderDownloads answers the downloads store with nothing and the album's folder with downloads.
const folderDownloads = (ds: ReturnType<typeof download>[]) => (url: string) => (url.includes('folder=') ? list(ds) : list([]))

test('the History cap opens the album\'s History, and the lit cap or Esc brings the Editor back', async () => {
  const { w, router, calls } = await at('/library/7', { '/api/library/history': { changes: [change(9)], next: null }, '/api/downloads': folderDownloads([]) })
  const caps = w.find('[aria-labelledby=ld-e] .tb').findAll('button').map((b) => b.text())
  expect(caps.indexOf('History')).toBe(caps.indexOf('All fields') + 1)
  expect(caps.indexOf('Delete')).toBe(caps.indexOf('History') + 1)
  await w.find('[aria-labelledby=ld-e] .tb').findAll('button').find((b) => b.text() === 'History')!.trigger('click')
  await flushPromises()
  expect(router.currentRoute.value.fullPath).toBe('/library/7?view=history')
  const win = w.find('[aria-labelledby=ld-ah]')
  expect(win.find('.tb').text()).toContain('Blue')
  expect(w.find('[aria-labelledby=ld-e]').exists()).toBe(false)
  expect(w.find('[aria-labelledby=ld-t]').exists()).toBe(false)
  expect(calls.some((c) => c.url === '/api/library/history?album=7')).toBe(true)
  const lit = win.find('.tb button[aria-pressed=true]')
  expect(lit.text()).toBe('History')
  await lit.trigger('click')
  await flushPromises()
  expect(router.currentRoute.value.fullPath).toBe('/library/7')
  expect(w.find('[aria-labelledby=ld-e]').exists()).toBe(true)
  await router.push('/library/7?view=history')
  await flushPromises()
  await key('Escape')
  expect(router.currentRoute.value.fullPath).toBe('/library/7')
  w.unmount()
})

test('album History names each change, its author, its tracks, its tags and its state', async () => {
  const changes = [
    change(20, { state: 'queued', finished_at: null }),
    change(19, { tags: 0, cover: true, tracks: 0, author: 'CLI' }),
    change(18, { run: { fixes: ['replaygain'], albums: 20, files: 240, skipped: 0, failed: 0 }, tags: 44, tracks: 0 }),
    change(17, { tags: 4, cover: true, tracks: 1, state: 'partial', author: undefined }),
    change(16, { undone: true, author: 'Anonymous' }),
    change(15, { kind: 'delete', state: 'done', tags: 0, tracks: 0 }),
  ]
  const { w } = await at('/library/7?view=history', { '/api/library/history': { changes, next: null }, '/api/downloads': folderDownloads([]) })
  const rows = w.findAll('.g-ah:not(.thead)')
  const cells = (i: number) => rows[i]!.findAll('[role=cell]').map((c) => c.text())
  expect(rows.map((r) => r.find('.ttl').text())).toEqual(['Save', 'Save: cover', 'Run: ReplayGain', 'Save', 'Save', 'Delete'])
  expect(rows.map((r) => r.find('.by').text())).toEqual(['By Tikhon', 'By CLI', 'By Tikhon', 'By Unknown', 'By Anonymous', 'By Tikhon'])
  expect(rows.map((r) => r.find('.sub').text())).toEqual(['By Tikhon · 11 tracks', 'By CLI', 'By Tikhon · Run on 20 albums, undone together', 'By Unknown · 1 track', 'By Anonymous · 11 tracks', 'By Tikhon'])
  expect(rows.map((r) => r.find('.pill').text())).toEqual(['Saving', 'Saved', 'Saved', 'Partial', 'Undone', 'Deleted'])
  expect(cells(1)[1]).toBe('Cover')
  expect(cells(3)[1]).toBe('4 · Cover')
  expect(cells(5)[1]).toBe('')
  expect(rows.map((r) => r.find('button.key').exists() ? r.find('button.key').text() : '')).toEqual(['', 'Undo', 'Undo run', 'Undo', 'Redo', ''])
  w.unmount()
})

test('Undo run undoes the whole run, and a run opened here lists only this album\'s files', async () => {
  const run = change(18, { run: { fixes: ['replaygain'], albums: 20, files: 240, skipped: 0, failed: 0 }, tags: 44 })
  const file = { track_id: 1, path: 'rock/x/1.flac', kind: 'audio', written: true, revision: 'r', cover_before: '', cover_after: '', keys: [{ key: 'REPLAYGAIN_TRACK_GAIN', before: [], after: ['-7.1 dB'] }] }
  const { w, calls } = await at('/library/7?view=history', {
    '/api/library/history': { changes: [run], next: null },
    '/api/library/changes/18/undo': { ...run, id: 30, kind: 'undo', target: 18, state: 'queued' },
    '/api/library/changes/18': { ...run, files: [file] },
    '/api/downloads': folderDownloads([]),
  })
  await w.find('.g-ah:not(.thead) .lib-open').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url === '/api/library/changes/18?album=7')).toBe(true)
  const line = w.find('.lib-ba .g-ba:not(.thead)')
  expect(line.text()).toContain('1.flac')
  expect(line.text()).not.toContain('x/1.flac')
  await button(w, 'Undo run').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url === '/api/library/changes/18/undo' && c.init?.method === 'POST')).toBe(true)
  w.unmount()
})

test('the time is relative, and a hover note gives the full date', async () => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
  try {
    const created = new Date(2026, 10, 11, 12, 31)
    const { w } = await at('/library/7?view=history', { '/api/library/history': { changes: [change(9, { created_at: created.toISOString() })], next: null }, '/api/downloads': folderDownloads([]) })
    const when = w.find('.g-ah:not(.thead) .has-tip')
    expect(when.text()).toMatch(/ago|just now/)
    await when.trigger('pointerenter', { pointerType: 'mouse' })
    await vi.advanceTimersByTimeAsync(400)
    expect(document.querySelector('.tipbox')?.textContent).toBe('Wednesday 11 November 2026, 12:31')
    await when.trigger('pointerleave', { pointerType: 'mouse' })
    expect(document.querySelector('.tipbox')).toBeNull()
    w.unmount()
  } finally {
    vi.useRealTimers()
  }
})

test('the download that brought the album comes last in its History, with an Open link', async () => {
  const { w, calls } = await at('/library/7?view=history', { '/api/library/history': { changes: [change(9)], next: null }, '/api/downloads': folderDownloads([albumDownload]) })
  expect(calls.some((c) => c.url === '/api/downloads?folder=rock%2Fx')).toBe(true)
  const part = w.find('[aria-label=Download]')
  expect(part.find('.lib-h').text()).toBe('Download')
  const r = part.find('.g-ah')
  expect(r.find('.ttl').text()).toBe('Downloaded from Qobuz')
  expect(r.find('.sub').text()).toBe('By Telegram @tikhon · Max')
  expect(r.find('.pill').text()).toBe('Done')
  expect(r.find('a[href="/downloads/418"]').text()).toBe('Open')
  w.unmount()
})

test('album History with no saves shows NO SAVES, and no Download part without a download', async () => {
  const { w } = await at('/library/7?view=history', { '/api/library/history': { changes: [], next: null }, '/api/downloads': folderDownloads([]) })
  expect(w.find('[aria-labelledby=ld-ah]').text()).toContain('NO SAVES')
  expect(w.find('[aria-label=Download]').exists()).toBe(false)
  w.unmount()
})

test('a failed downloads call leaves the Download part out and the History as it is', async () => {
  const { w } = await at('/library/7?view=history', {
    '/api/library/history': { changes: [change(9)], next: null },
    '/api/downloads': (url: string) => (url.includes('folder=') ? new Reply(500, { error: 'down' }) : list([])),
  })
  expect(w.find('[aria-label=Download]').exists()).toBe(false)
  expect(w.findAll('.g-ah:not(.thead)').length).toBe(1)
  expect(w.find('[aria-labelledby=ld-ah] [role=alert]').exists()).toBe(false)
  w.unmount()
})

test('Load more reads the album\'s next page', async () => {
  const { w, calls } = await at('/library/7?view=history', {
    '/api/library/history': (url: string) => (url.includes('before=') ? { changes: [change(5)], next: null } : { changes: [change(9)], next: 9 }),
    '/api/downloads': folderDownloads([albumDownload]),
  })
  await button(w, 'Load more').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url === '/api/library/history?before=9&album=7')).toBe(true)
  expect(w.findAll('[aria-labelledby=ld-ah] [role=table]')[0]!.findAll('.g-ah:not(.thead)').length).toBe(2)
  expect(button(w, 'Load more')).toBeUndefined()
  w.unmount()
})

test('the global History keeps listing the whole library after an album\'s', async () => {
  const { w, router, calls } = await at('/library/7?view=history', { '/api/library/history': { changes: [change(9)], next: null }, '/api/downloads': folderDownloads([]) })
  await router.push('/library')
  await flushPromises()
  await button(w, 'History').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url === '/api/library/history')).toBe(true)
  expect(w.find('.g-lh:not(.thead) .ttl').text()).toBe('Blue')
  w.unmount()
})

const phoneAt = (path: string, over: Record<string, unknown> = {}) => {
  vi.stubGlobal('matchMedia', () => ({ matches: true, addEventListener() {}, removeEventListener() {} }))
  return at(path, over)
}
const saveFiles = [1, 2].map((n) => ({ track_id: n, path: `rock/x/${n}.flac`, kind: 'audio', written: true, revision: 'r', cover_before: '', cover_after: '', keys: [{ key: 'GENRE', before: ['Rock'], after: ['Folk'] }] }))
const phoneRun = change(18, { run: { fixes: ['replaygain'], albums: 20, files: 240, skipped: 0, failed: 0 }, tags: 44 })
const phoneChanges = [change(9), change(8, { undone: true }), phoneRun, change(6, { kind: 'delete', tags: 0, deleted: { files: 2, bytes: 10, albums: [], forgot: 0, navidrome: 'off', navidrome_tracks: 0 } })]
const phoneRoutes = (over: Record<string, unknown> = {}) => ({
  '/api/library/history': { changes: phoneChanges, next: null },
  '/api/library/changes/9/undo': { ...change(30), kind: 'undo', target: 9, state: 'queued' },
  '/api/library/changes/8/redo': { ...change(31), kind: 'redo', target: 8, state: 'queued' },
  '/api/library/changes/18/undo': { ...phoneRun, id: 32, kind: 'undo', target: 18, state: 'queued' },
  '/api/library/changes/9': { ...change(9), files: saveFiles },
  '/api/library/changes/8': { ...change(8, { undone: true }), files: saveFiles },
  '/api/library/changes/18': { ...phoneRun, files: [saveFiles[0]] },
  '/api/library/changes/6': phoneChanges[3],
  '/api/downloads': folderDownloads([albumDownload]),
  ...over,
})
const phoneRow = (w: Awaited<ReturnType<typeof at>>['w'], title: string, i = 0) => w.findAll('[aria-labelledby=lh-t] button.ah-prow').filter((r) => r.find('.ttl').text() === title)[i]!
const undoSlot = (w: Awaited<ReturnType<typeof at>>['w']) => w.findAll('.stack > .win.slot').find((s) => s.find('.lib-save').exists())

test('on the phone the History cap sits before Delete and opens the album\'s History, and the back button returns', async () => {
  const { w, router, calls } = await phoneAt('/library/7', phoneRoutes())
  const caps = w.find('[aria-labelledby=la-t] .tb').findAll('button').map((b) => b.text() || b.attributes('aria-label'))
  expect(w.get('[aria-labelledby=la-t] .tb').classes()).toContain('album-tb')
  expect(caps).toEqual(['Back to the list', 'History', 'Delete', '?'])
  await w.find('[aria-labelledby=la-t] .tb').findAll('button').find((b) => b.text() === 'History')!.trigger('click')
  await flushPromises()
  expect(router.currentRoute.value.fullPath).toBe('/library/7?view=history')
  expect(w.find('[aria-labelledby=la-t]').exists()).toBe(false)
  const page = w.find('[aria-labelledby=lh-t]')
  expect(page.find('h1').text()).toBe('History')
  expect(page.find('.lib-h').text()).toContain('Blue')
  expect(page.find('.lib-h').text()).toContain('Joni')
  expect(calls.some((c) => c.url === '/api/library/history?album=7')).toBe(true)
  await page.find('button[aria-label="Back to the album"]').trigger('click')
  await flushPromises()
  expect(router.currentRoute.value.fullPath).toBe('/library/7')
  expect(w.find('[aria-labelledby=la-t]').exists()).toBe(true)
  w.unmount()
})

test('on the phone opening /library/7?q= directly preserves ?q= through History, Issues, Field, Guide, and Back to list', async () => {
  const { w, router, calls } = await phoneAt('/library/7?q=Miles', phoneRoutes())
  try {
    // History and back.
    await w.find('[aria-labelledby=la-t] .tb').findAll('button').find((b) => b.text() === 'History')!.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?view=history&q=Miles')
    await w.find('[aria-labelledby=lh-t] button[aria-label="Back to the album"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?q=Miles')

    // Issues and back.
    await w.get('button.lib-irow').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?view=issues&q=Miles')
    expect(w.get('[aria-labelledby=li-t] .tb').classes()).not.toContain('album-tb')
    await w.find('[aria-labelledby=li-t] button[aria-label="Back to the album"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?q=Miles')

    // Field page and back.
    await w.findAll('button.pf-open').find((b) => b.text().includes('Album'))!.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.query.q).toBe('Miles')
    await w.find('[aria-labelledby=lf-t] button[aria-label="Back to the album"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?q=Miles')

    // Tagging guide via ? note and back.
    await w.find('[aria-labelledby=la-t] button[aria-label="Note on this page"]').trigger('click')
    await flushPromises()
    await button(w, 'Tagging guide').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?view=guide&q=Miles')
    await w.find('[aria-labelledby=lg-t] button[aria-label="Back to the album"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library/7?q=Miles')

    // Back to list keeps ?q=Miles and queries the backend with q=Miles.
    await w.find('[aria-labelledby=la-t] button[aria-label="Back to the list"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/library?q=Miles')
    expect((w.get('input[type="search"]').element as HTMLInputElement).value).toBe('Miles')
    expect(calls.some((c) => c.url.startsWith('/api/library/albums?') && c.url.includes('q=Miles'))).toBe(true)
  } finally {
    w.unmount()
  }
})

test('on the phone History rows name the change, its author and time, its pill and its tags, and carry no keys', async () => {
  const changes = [change(9), change(19, { tags: 0, cover: true, author: 'CLI' }), change(17, { tags: 4, cover: true, state: 'partial', author: undefined }), phoneRun, phoneChanges[3]!]
  const { w } = await phoneAt('/library/7?view=history', phoneRoutes({ '/api/library/history': { changes, next: null } }))
  const rows = w.findAll('[aria-labelledby=lh-t] button.ah-prow')
  expect(rows.map((r) => r.find('.ttl').text())).toEqual(['Save', 'Save: cover', 'Save', 'Run: ReplayGain', 'Delete'])
  expect(rows.map((r) => r.find('.by').text())).toEqual(['By Tikhon', 'By CLI', 'By Unknown', 'By Tikhon', 'By Tikhon'])
  expect(rows[0]!.find('.sub').text()).toMatch(/^By Tikhon · \d+ days? ago$/)
  expect(rows.map((r) => r.find('.pill').text())).toEqual(['Saved', 'Saved', 'Partial', 'Saved', 'Deleted'])
  expect(rows.map((r) => r.find('.lib-q .sub').text())).toEqual(['2 tags', 'Cover', '4 · Cover', '44 tags', ''])
  expect(w.find('[aria-labelledby=lh-t] .key:not(.block)').exists()).toBe(false)
  expect(w.find('[aria-labelledby=lh-t] .g-ah').exists()).toBe(false)
  expect(undoSlot(w)).toBeUndefined()
  w.unmount()
})

test('on the phone an opened Save stacks Before over After, and its Undo sits in the slot above the tab bar', async () => {
  const { w, calls } = await phoneAt('/library/7?view=history', phoneRoutes())
  await phoneRow(w, 'Save').trigger('click')
  await flushPromises()
  expect(phoneRow(w, 'Save').attributes('aria-expanded')).toBe('true')
  const lines = w.findAll('[aria-labelledby=lh-t] .ah-pline')
  expect(lines.map((l) => l.findAll('span').map((s) => s.text()))).toEqual([['GENRE · All tracks', 'Before', 'Rock', 'After', 'Folk']])
  expect(w.find('[aria-labelledby=lh-t] .g-ba').exists()).toBe(false)
  const slot = undoSlot(w)!
  expect(slot.find('[role=group]').attributes('aria-label')).toBe('Undo this Save')
  expect(slot.find('.lcd').text()).toBe('2 TAGS ON 2 TRACKS')
  expect(slot.findAll('button').map((b) => b.text())).toEqual(['Undo'])
  await slot.find('button').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url === '/api/library/changes/9/undo' && c.init?.method === 'POST')).toBe(true)
  // Closing the change empties the slot.
  await phoneRow(w, 'Save').trigger('click')
  await flushPromises()
  expect(undoSlot(w)).toBeUndefined()
  w.unmount()
})

test('on the phone an undone Save offers Redo in the slot', async () => {
  const { w, calls } = await phoneAt('/library/7?view=history', phoneRoutes())
  await phoneRow(w, 'Save', 1).trigger('click')
  await flushPromises()
  const slot = undoSlot(w)!
  expect(slot.find('[role=group]').attributes('aria-label')).toBe('Redo this Save')
  await button(w, 'Redo').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url === '/api/library/changes/8/redo' && c.init?.method === 'POST')).toBe(true)
  w.unmount()
})

test('on the phone an opened run lists only this album\'s lines, with Undo run in the slot', async () => {
  const { w, calls } = await phoneAt('/library/7?view=history', phoneRoutes())
  await phoneRow(w, 'Run: ReplayGain').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url === '/api/library/changes/18?album=7')).toBe(true)
  const panel = w.find('[aria-labelledby=lh-t] .lib-ba')
  expect(panel.find('.ah-note').text()).toBe('Run on 20 albums, undone together. The lines below are this album\'s.')
  expect(panel.findAll('.ah-pline').map((l) => l.find('.mono').text())).toEqual(['GENRE · 1.flac'])
  const slot = undoSlot(w)!
  expect(slot.find('.lcd').text()).toBe('RUN ON 20 ALBUMS')
  expect(slot.find('[role=group]').attributes('aria-label')).toBe('Undo the run')
  await button(w, 'Undo run').trigger('click')
  await flushPromises()
  expect(calls.some((c) => c.url === '/api/library/changes/18/undo' && c.init?.method === 'POST')).toBe(true)
  w.unmount()
})

test('on the phone an opened delete shows what it removed and leaves the slot empty', async () => {
  const { w } = await phoneAt('/library/7?view=history', phoneRoutes())
  await phoneRow(w, 'Delete').trigger('click')
  await flushPromises()
  expect(w.find('[aria-labelledby=lh-t] .g-del').text()).toContain('rock/x')
  expect(undoSlot(w)).toBeUndefined()
  expect(button(w, 'Undo')).toBeUndefined()
  w.unmount()
})

test('on the phone a Save still writing shows Saving in the slot, with no key', async () => {
  const { w } = await phoneAt('/library/7?view=history', phoneRoutes({ '/api/library/history': { changes: [change(9, { state: 'writing', finished_at: null })], next: null } }))
  await phoneRow(w, 'Save').trigger('click')
  await flushPromises()
  const slot = undoSlot(w)!
  expect(slot.find('[role=status]').text()).toBe('SAVING 2 FILES')
  expect(slot.find('button').exists()).toBe(false)
  w.unmount()
})

test('on the phone the download that brought the album comes last, and the row opens it', async () => {
  const { w } = await phoneAt('/library/7?view=history', phoneRoutes())
  const page = w.find('[aria-labelledby=lh-t] .vscroll')
  const heads = page.findAll('.lib-h').map((h) => h.text())
  expect(heads.at(-1)).toBe('Download')
  const last = page.findAll('.ah-prow').at(-1)!
  expect(last.element.tagName).toBe('A')
  expect(last.attributes('href')).toBe('/downloads/418')
  expect(last.find('.ttl').text()).toBe('Downloaded from Qobuz')
  expect(last.find('.sub').text()).toMatch(/^By Telegram @tikhon · \d+ days? ago$/)
  expect(last.find('.pill').text()).toBe('Done')
  expect(last.find('.lib-q .sub').text()).toBe('Max')
  w.unmount()
})

test('on the phone History with no saves shows NO SAVES and the download', async () => {
  const { w } = await phoneAt('/library/7?view=history', phoneRoutes({ '/api/library/history': { changes: [], next: null } }))
  const page = w.find('[aria-labelledby=lh-t]')
  expect(page.text()).toContain('NO SAVES')
  expect(page.find('a.ah-prow').attributes('href')).toBe('/downloads/418')
  w.unmount()
})

test('on the phone the ? cap explains History and gives the open change\'s full date, with no Tagging guide link', async () => {
  const created = new Date(2026, 10, 11, 12, 31)
  const { w } = await phoneAt('/library/7?view=history', phoneRoutes({ '/api/library/history': { changes: [change(9, { created_at: created.toISOString() })], next: null } }))
  await w.find('[aria-labelledby=lh-t] .wbtn.q').trigger('click')
  await flushPromises()
  const note = w.find('.stack > .win.slot[role=note]')
  expect(note.text()).toContain('Undo puts the tags back')
  expect(note.text()).not.toContain('This change started')
  expect(button(w, 'Tagging guide')).toBeUndefined()
  await phoneRow(w, 'Save').trigger('click')
  await flushPromises()
  expect(w.find('.stack > .win.slot[role=note]').text()).toContain('This change started Wednesday 11 November 2026, 12:31.')
  await w.find('[aria-labelledby=lh-t] button[aria-label="Back to the album"]').trigger('click')
  await flushPromises()
  expect(w.find('.stack > .win.slot[role=note]').exists()).toBe(false)
  w.unmount()
})

test('on the phone the Release type page offers the MusicBrainz types', async () => {
  const { w } = await phoneAt('/library/7?field=releasetype')
  expect(w.find('h1').text()).toBe('Release type')
  expect(w.get('#lf-t').classes()).toContain('ell')
  expect(w.find('.lbl-f input').attributes('list')).toBe('pf-releasetype-choices')
  expect(w.findAll('#pf-releasetype-choices option').map((o) => o.attributes('value'))).toContain('soundtrack')
  expect(w.text()).toContain('Add value')
  w.unmount()
})

test('on the phone the album lists Artists and Album artists, and the Artists page adds values', async () => {
  const { w, router } = await phoneAt('/library/7', { '/api/library/albums/7/suggestions': credits })
  const labels = w.findAll('.pf .pf-l').map((l) => l.text())
  expect(labels.slice(0, 6)).toEqual(['Title', 'Artist', 'Artists', 'Album', 'Album Artist', 'Album artists'])
  await w.find('button[aria-label="Edit Artists, now Empty"]').trigger('click')
  await flushPromises()
  expect(router.currentRoute.value.query.field).toBe('artists')
  await w.find('.sug').trigger('click')
  expect(w.findAll('.lbl-f input').map((i) => (i.element as HTMLInputElement).value)).toEqual(['Joni Mitchell', 'David Crosby'])
  expect(w.text()).toContain('Add value')
  w.unmount()
})

test('on the phone a field page folds the rivals of a taken suggestion into one chip', async () => {
  const { w } = await phoneAt('/library/7?field=album', { '/api/library/albums/7/suggestions': rivals })
  expect(w.findAll('.sug')).toHaveLength(2)
  await w.find('.sug').trigger('click')
  expect(w.findAll('.sug').map((s) => s.text())).toEqual(['1 other'])
  expect(w.find('.sug').classes()).toContain('block')
  await button(w, 'Show 1 other suggestion for Album').trigger('click')
  expect(w.findAll('.sug').map((s) => s.text())).toEqual([expect.stringContaining('Blue (2022)')])
  w.unmount()
})

test('History deep link with ?history=1&change=N selects and opens change N on desktop', async () => {
  const file = { track_id: 1, path: 'rock/x/1.flac', kind: 'audio', written: true, revision: 'r', cover_before: '', cover_after: '', keys: [{ key: 'GENRE', before: ['Rock'], after: ['Folk'] }] }
  const c1 = change(31)
  const c2 = change(30)
  const { w, calls } = await at('/library?history=1&change=31', {
    '/api/library/history': { changes: [c1, c2], next: null },
    '/api/library/changes/31': { ...c1, files: [file] },
  })
  const row = w.get('[data-change="31"]')
  expect(row.classes()).toContain('cur')
  expect(row.text()).toContain('Change 31')
  expect(row.find('button.lib-open').attributes('aria-expanded')).toBe('true')
  expect(calls.some((c) => c.url === '/api/library/changes/31')).toBe(true)
  w.unmount()
})

test('on the phone History deep link with ?view=history&change=N selects and opens change N', async () => {
  const file = { track_id: 1, path: 'rock/x/1.flac', kind: 'audio', written: true, revision: 'r', cover_before: '', cover_after: '', keys: [{ key: 'GENRE', before: ['Rock'], after: ['Folk'] }] }
  const c1 = change(31)
  const c2 = change(30)
  const { w, calls } = await phoneAt('/library/7?view=history&change=31', phoneRoutes({
    '/api/library/history': { changes: [c1, c2], next: null },
    '/api/library/changes/31': { ...c1, files: [file] },
  }))
  const row = w.get('[data-change="31"]')
  expect(row.classes()).toContain('cur')
  expect(row.attributes('aria-expanded')).toBe('true')
  expect(calls.some((c) => c.url === '/api/library/changes/31?album=7')).toBe(true)
  w.unmount()
})

test('History deep link pages past 10 extra pages and shows an unavailable status when the linked change is missing', async () => {
  const file = { track_id: 1, path: 'rock/x/1.flac', kind: 'audio', written: true, revision: 'r', cover_before: '', cover_after: '', keys: [{ key: 'GENRE', before: ['Rock'], after: ['Folk'] }] }
  // 13 pages (ids 13 down to 1); target change is 1 on page 13.
  const { w, calls } = await at('/library?history=1&change=1', {
    '/api/library/history': (url: string) => {
      const m = /before=(\d+)/.exec(url)
      const id = m ? Number(m[1]) - 1 : 13
      return { changes: [change(id)], next: id > 1 ? id : null }
    },
    '/api/library/changes/1': { ...change(1), files: [file] },
  })
  const row = w.get('[data-change="1"]')
  expect(row.classes()).toContain('cur')
  expect(row.find('button.lib-open').attributes('aria-expanded')).toBe('true')
  expect(calls.some((c) => c.url === '/api/library/changes/1')).toBe(true)
  w.unmount()

  // Missing change after exhausting history shows a status notice.
  const { w: w2 } = await at('/library?history=1&change=999', {
    '/api/library/history': { changes: [change(31)], next: null },
  })
  expect(w2.text()).toContain('Change 999 is no longer in history.')
  w2.unmount()

  // Concurrent history.more() calls for the same cursor share one request and never duplicate rows.
  let pageCalls = 0
  let resolvePage!: (v: unknown) => void
  stubApi({
    '/api/library/history': (url: string) => {
      if (url.includes('before=31')) {
        pageCalls++
        return new Promise((r) => { resolvePage = r })
      }
      return { changes: [change(31)], next: 31 }
    },
  })
  const { useHistory } = await import('../stores/history')
  const h = useHistory()
  await h.load(null)
  const p1 = h.more()
  const p2 = h.more()
  resolvePage({ changes: [change(30)], next: null })
  await Promise.all([p1, p2])
  expect(pageCalls).toBe(1)
  expect(h.changes.map((c) => c.id)).toEqual([31, 30])
})

test('with downloads disabled, Library hides empty Source column, download links, and folder download lookups', async () => {
  const noDownloads = {
    '/api/downloads': new Reply(404, { error: 'Not Found' }),
    '/api/sources': new Reply(404, { error: 'Not Found' }),
    '/api/library/filters': { albums: 1, issues: 0, no_mbid: 0, kinds: [], folders: [{ name: 'rock', albums: 1 }], sources: [], no_source: 1, types: [] },
    '/api/library/albums': { albums: [row({ source: { id: '', name: '' } })], total: 1, limit: 100, offset: 0 },
  }
  const { w } = await at('/library', noDownloads)
  expect(w.find('.lib-src').exists()).toBe(false)
  expect(w.find('.g-lib.no-src').exists()).toBe(true)
  await w.find('button[aria-haspopup="menu"]').trigger('click')
  expect(w.find('[role=menu]').text()).not.toContain('No known source')
  w.unmount()

  // Existing album provenance stays visible, without dead /downloads links or folder download requests.
  const { w: w2, calls } = await at('/library/7?view=history', {
    '/api/downloads': new Reply(404, { error: 'Not Found' }),
    '/api/sources': new Reply(404, { error: 'Not Found' }),
    '/api/library/history': { changes: [change(9)], next: null },
  })
  expect(calls.some((c) => c.url.includes('folder='))).toBe(false)
  expect(w2.find('a[href="/downloads/418"]').exists()).toBe(false)
  w2.unmount()

  const { w: w3 } = await at('/library/7', {
    '/api/downloads': new Reply(404, { error: 'Not Found' }),
    '/api/sources': new Reply(404, { error: 'Not Found' }),
    '/api/library/albums/7': detail({ source: { ...row().source, link: 'https://play.qobuz.com/album/abc' } }),
  })
  expect(w3.find('.lib-from').text()).toContain('Downloaded from Qobuz')
  expect(w3.find('a[href="/downloads/418"]').exists()).toBe(false)
  expect(w3.find('a[href="https://play.qobuz.com/album/abc"]').exists()).toBe(true)
  w3.unmount()
})

test('a stale album history download error does not clear the current album downloads', async () => {
  let rejectFirst!: (v: unknown) => void
  const albumA = detail({ id: 7, folder: 'qobuz/Album A', title: 'Album A' })
  const albumB = detail({ id: 8, folder: 'qobuz/Album B', title: 'Album B' })
  const { w, router } = await at('/library/7?view=history', {
    '/api/library/albums/7': albumA,
    '/api/library/albums/8': albumB,
    '/api/library/history': { changes: [], next: null },
    '/api/downloads?folder=qobuz%2FAlbum%20A': () =>
      new Promise((resolve) => {
        rejectFirst = resolve
      }),
    '/api/downloads?folder=qobuz%2FAlbum%20B': { downloads: [download(99, { title: 'Album B Download', status: 'done', folder: 'qobuz/Album B' })], next: null },
  })
  await router.push('/library/8?view=history')
  await flushPromises()
  expect(w.text()).toContain('Downloaded')

  rejectFirst(new Reply(500, { error: 'boom' }))
  await flushPromises()
  expect(w.text()).toContain('Downloaded')
  w.unmount()
})

test('a stale lyrics lookup from an earlier track does not overwrite the active lyrics dialog', async () => {
  let resolveTrack1!: (v: unknown) => void
  const { w } = await at('/library/7', {
    '/api/library/albums/7': detail({
      tracks: [
        { ...track(1), title: 'First', standard: [{ key: 'TITLE', fields: ['title'], values: ['First'] }, { key: 'LYRICS', fields: ['lyrics'], values: ['Old 1'] }] },
        { ...track(2), title: 'Second', standard: [{ key: 'TITLE', fields: ['title'], values: ['Second'] }, { key: 'LYRICS', fields: ['lyrics'], values: ['Old 2'] }] },
      ],
    }),
    '/api/library/tracks/1/suggestions': () => new Promise((r) => { resolveTrack1 = r }),
    '/api/library/tracks/2/suggestions': { suggestions: [{ field: 'lyrics', values: ['Line B1\nLine B2'], source: 'LRCLIB', confidence: 92 }], unavailable: [] },
  })
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  const trackBtns = w.findAll('.lib-tracks button.lib-open')
  await trackBtns[1]!.trigger('click')
  await w.find('#tag-LYRICS').trigger('click')
  await flushPromises()
  await w.find('[role="dialog"] button[aria-label="Close"]').trigger('click')

  await trackBtns[2]!.trigger('click')
  await w.find('#tag-LYRICS').trigger('click')
  await flushPromises()
  expect(w.find('[role="dialog"]').text()).toContain('2 lines')

  resolveTrack1({ suggestions: [{ field: 'lyrics', values: ['Stale 1\nStale 2\nStale 3\nStale 4'], source: 'LRCLIB', confidence: 99 }], unavailable: [] })
  await flushPromises()
  expect(w.find('[role="dialog"]').text()).toContain('2 lines')
  expect(w.find('[role="dialog"]').text()).not.toContain('4 lines')
  w.unmount()
})

test('switching tracks closes an open lyrics dialog so track A text cannot be applied to track B', async () => {
  const { w } = await at('/library/7', {
    '/api/library/albums/7': detail({
      tracks: [
        { ...track(1), title: 'First', standard: [{ key: 'TITLE', fields: ['title'], values: ['First'] }, { key: 'LYRICS', fields: ['lyrics'], values: ['Lyrics A'] }] },
        { ...track(2), title: 'Second', standard: [{ key: 'TITLE', fields: ['title'], values: ['Second'] }, { key: 'LYRICS', fields: ['lyrics'], values: ['Lyrics B'] }] },
      ],
    }),
    '/api/library/tracks/1/suggestions': { suggestions: [{ field: 'lyrics', values: ['Suggested A'], source: 'LRCLIB', confidence: 90 }], unavailable: [] },
  })
  await button(w, 'All fields').trigger('click')
  await flushPromises()
  const trackBtns = w.findAll('.lib-tracks button.lib-open')
  await trackBtns[1]!.trigger('click')
  await w.find('#tag-LYRICS').trigger('click')
  await flushPromises()
  expect(w.find('[role="dialog"]').exists()).toBe(true)

  const { useEditor } = await import('../stores/editor')
  useEditor().trackId = 2
  await flushPromises()
  expect(w.find('[role="dialog"]').exists()).toBe(false)
  expect(useEditor().staged).toBe(0)
  w.unmount()
})

test('up and down arrows switch open albums, Escape closes layers, and genre input suggests and marks typos', async () => {
  const { w, router } = await at('/library/7', {
    '/api/library/albums': { albums: [row({ id: 7, title: 'Blue' }), row({ id: 8, title: 'Hejira' })], total: 2, limit: 100, offset: 0 },
    '/api/library/albums/8': detail({ id: 8, title: 'Hejira' }),
    '/api/library/albums/8/suggestions': suggestions,
    '/api/library/genres': { ready: true, genres: [{ name: 'Jazz-Rock', albums: 14 }, { name: 'Folk', albums: 20 }] },
  })

  // ArrowDown / j switches directly to the next album when an album is open.
  await key('ArrowDown')
  expect(router.currentRoute.value.path).toBe('/library/8')
  await key('k')
  expect(router.currentRoute.value.path).toBe('/library/7')

  // Typing a typo in Genre shows dropdown and marks possible typo below; clicking fixes and stages it.
  const genreInput = w.get('#lf-genre')
  await genreInput.trigger('focus')
  await genreInput.setValue('jazz rock')
  await flushPromises()
  expect(w.get('[data-target="genre"] .genre-hint').text()).toContain('Jazz-Rock')
  await w.get('[data-target="genre"] .genre-hint button.link').trigger('click')
  await flushPromises()
  expect((w.get('#lf-genre').element as HTMLInputElement).value).toBe('Jazz-Rock')
  expect(w.find('[data-target="genre"] .genre-hint').exists()).toBe(false)

  // Escape blurs input first, then closes the album on the next Escape.
  ;(genreInput.element as HTMLElement).focus()
  await key('Escape')
  expect(document.activeElement).not.toBe(genreInput.element)
  expect(router.currentRoute.value.path).toBe('/library/7')
  await key('Escape')
  expect(router.currentRoute.value.path).toBe('/library')

  // Clicking row 0, pressing Escape, stepping with ArrowDown, and pressing Enter opens row 1 (not row 0).
  const openBtns = w.findAll('.lib-list .row:not(.thead) .lib-open')
  ;(openBtns[0]!.element as HTMLElement).focus()
  await openBtns[0]!.trigger('click')
  await flushPromises()
  expect(router.currentRoute.value.path).toBe('/library/7')
  await key('Escape')
  expect(router.currentRoute.value.path).toBe('/library')

  const scrolled: Element[] = []
  const origScroll = HTMLElement.prototype.scrollIntoView
  HTMLElement.prototype.scrollIntoView = function () { scrolled.push(this) }
  try {
    await key('ArrowDown')
    await flushPromises()
    expect(document.activeElement).not.toBe(openBtns[0]!.element)
    expect(scrolled.at(-1)?.classList.contains('kc')).toBe(true)
    expect(scrolled.at(-1)?.textContent).toContain('Hejira')
    await key('Enter')
    expect(router.currentRoute.value.path).toBe('/library/8')
  } finally {
    HTMLElement.prototype.scrollIntoView = origScroll
  }

  // Pressing x selects the current row and opens Bulk run; Escape closes Bulk run, then exits Select and clears picks.
  await key('Escape')
  await key('x')
  const { useBulk } = await import('../stores/bulk')
  expect(useBulk().selecting).toBe(true)
  expect(useBulk().panel).toBe(true)
  expect(useBulk().count).toBe(1)
  await key('Escape')
  expect(useBulk().panel).toBe(false)
  expect(useBulk().selecting).toBe(true)
  await key('Escape')
  expect(useBulk().selecting).toBe(false)
  expect(useBulk().count).toBe(0)

  // Desktop All fields uses GenreInput for genre keys.
  await router.push('/library/7')
  await flushPromises()
  await key('a')
  await flushPromises()
  expect(w.find('[data-target="genre"] input[role="combobox"]').exists()).toBe(true)
  w.unmount()
})
