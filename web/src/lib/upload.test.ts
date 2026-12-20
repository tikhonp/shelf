import { expect, test } from 'vitest'
import { collectDropFiles, prepareSelection, uploadMeterCells, validateFolderName } from './upload'

const mk = (name: string, bytes = 128) => new File([new Uint8Array(bytes)], name)
const sel = (items: (string | [string, number])[], coverNames?: string[]) =>
  prepareSelection(items.map((x) => { const [path, n] = Array.isArray(x) ? x : [x, 128]; return { file: mk(path.split('/').pop()!, n), path } }), coverNames)

test('prepareSelection mirrors folder layout, promotes single root cover, and skips system files', () => {
  const root = 'The Black Dog - Temple of Transparent Balls (2007)'
  const res = sel([
    [`${root}/01 Cost I.flac`, 500], [`${root}/03 4.7.8..flac`, 600],
    [`${root}/Temple Of Transparent Balls.jpeg`, 200], [`${root}/album.cue`, 40], [`${root}/rip.log`, 40],
    [`${root}/.DS_Store`, 12], [`${root}/._01 Cost I.flac`, 12], [`${root}/shelf.txt`, 12], [`${root}/loop.mp4`, 12],
  ])
  expect(res).toMatchObject({ error: '', archive: false, defaultFolder: root, audioCount: 2, coverName: 'cover.jpg', warnings: [] })
  expect(res.files.length).toBe(5)
  expect(res.skipped.length).toBe(4)
  expect(res.files.find((f) => f.coverPromoted)?.sourcePath).toBe('Temple Of Transparent Balls.jpeg')
})

test('prepareSelection handles ZIP, subfolders, CUE warning, rejections, collisions, and cover_names', () => {
  expect(sel([['Bandcamp Album.zip', 1024]])).toMatchObject({ error: '', archive: true, defaultFolder: 'Bandcamp Album' })
  expect(sel(['Album/CD 1/01.flac', 'Album/Bonus/02.flac']).files.map((f) => f.destPath)).toEqual(['Bonus/02.flac', 'CD 1/01.flac'])
  expect(sel(['Album/CD 1/Extra/01.flac']).error).toContain('deeper than one level')
  expect(sel(['Album/01\\bad.flac']).error).toContain('Invalid file path')
  expect(sel(['Album/01\x07.flac']).error).toContain('Invalid file path')
  expect(sel(['Album/album.flac', 'Album/album.cue']).warnings).toEqual(['CUE sheets are not split. Shelf will upload 1 audio track.'])
  expect(sel([['Album/Bonus', 16], 'Album/bonus/01.flac']).error).toContain('Duplicate file name')
  expect(sel(['Album/bonus/01.flac', ['Album/Bonus', 16]]).error).toContain('Duplicate file name')
  expect(sel(['Album/Disc 1/01.flac', 'Album/disc 1/cover.gif']).error).toContain('Inconsistent subfolder name')
  expect(sel(['Album/cover.jpg/01.flac', 'Album/art.jpg'])).toMatchObject({ error: '', coverName: '' })

  const dotted = sel(['Album/01.flac', 'Album/front.large.webp', 'Album/back.jpg'])
  expect(dotted.coverName).toBe('front.large.webp')
  expect(dotted.files.find((f) => f.sourcePath === 'back.jpg')?.destPath).toBe('back.jpg')

  const coverOnly = sel(['Album/01.flac', 'Album/front.large.webp', 'Album/back.jpg'], ['cover.*'])
  expect(coverOnly.coverName).toBe('cover.jpg')
  expect(coverOnly.files.find((f) => f.coverPromoted)?.sourcePath).toBe('back.jpg')

  const folderOnly = sel(['Album/01.flac', 'Album/art.jpg'], ['folder.*'])
  expect(folderOnly.coverName).toBe('folder.jpg')
  expect(folderOnly.files.find((f) => f.coverPromoted)?.sourcePath).toBe('art.jpg')

  const noCovers = sel(['Album/01.flac', 'Album/art.jpg'], [])
  expect(noCovers.coverName).toBe('')
  expect(noCovers.files.some((f) => f.coverPromoted)).toBe(false)

  expect(sel(['Album/01.flac', 'Album/cover1.jpg', 'Album/art.jpg'], ['cover[12].jpg']).coverName).toBe('cover1.jpg')
  expect(sel(['Album/01.flac', 'Album/cover[12].jpg', 'Album/art.jpg'], ['cover[12].jpg']).coverName).toBe('')
  expect(sel(['Album/01.flac', 'Album/cover.2.jpg', 'Album/cover.10.jpg']).coverName).toBe('cover.10.jpg')

  expect(validateFolderName('CD 1')).toContain('disc folder')
  expect(validateFolderName('.hidden')).toContain('dot')
  expect(validateFolderName('...And Justice for All')).toBe('')
  expect(validateFolderName('@Recently-Snapshot')).toContain('reserved')
  expect(validateFolderName('Ж'.repeat(120))).toBe('')
  expect(validateFolderName('Ж'.repeat(121))).toContain('too long')
  expect(validateFolderName('The Black Dog - Temple (2007)')).toBe('')
})

test('collectDropFiles drains readEntries, snapshots protected mode, ignores empty dir, and uploadMeterCells caps at 40', async () => {
  const f1 = mk('01.flac'), f2 = mk('02.flac'), f3 = mk('03.flac')
  let calls = 0
  const dirEntry = {
    isFile: false, isDirectory: true, name: 'Album',
    createReader: () => ({
      readEntries: (ok: (e: unknown[]) => void) => {
        calls++
        ok(calls === 1 ? [{ isFile: true, isDirectory: false, name: '01.flac', file: (cb: (f: File) => void) => cb(f1) }]
          : calls === 2 ? [{ isFile: true, isDirectory: false, name: '02.flac', file: (cb: (f: File) => void) => cb(f2) }] : [])
      },
    }),
  }
  expect((await collectDropFiles({ items: [{ webkitGetAsEntry: () => dirEntry }], files: [] } as unknown as DataTransfer)).map((x) => x.path))
    .toEqual(['Album/01.flac', 'Album/02.flac'])

  let locked = false
  const mixedDt = {
    items: [
      { webkitGetAsEntry: () => (locked ? null : { isFile: true, isDirectory: false, name: '01.flac', file: (cb: (f: File) => void) => { locked = true; void Promise.resolve().then(() => cb(f1)) } }), getAsFile: () => (locked ? null : f1) },
      { webkitGetAsEntry: () => null, getAsFile: () => (locked ? null : f3) },
    ],
    get files() { return locked ? [] : [f1, f3] },
  } as unknown as DataTransfer
  expect((await collectDropFiles(mixedDt)).map((x) => x.path)).toEqual(['01.flac', '03.flac'])

  const emptyDirDt = {
    items: [{ webkitGetAsEntry: () => ({ isFile: false, isDirectory: true, name: 'Empty', createReader: () => ({ readEntries: (ok: (e: unknown[]) => void) => ok([]) }) }), getAsFile: () => mk('Empty', 0) }],
    files: [mk('Empty', 0)],
  } as unknown as DataTransfer
  expect(await collectDropFiles(emptyDirDt)).toEqual([])

  expect(uploadMeterCells(50, 100)).toEqual({ done: 20, total: 40 })
  expect(uploadMeterCells(3, 11)).toEqual({ done: 3, total: 11 })
})
