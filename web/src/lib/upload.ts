import { computed, ref } from 'vue'
import type { UploadSkipped } from '../api/types'

export interface PickedEntry { file: File; path: string }
export interface PlannedUploadFile { file: File; sourcePath: string; destPath: string; audio: boolean; coverPromoted: boolean }
export interface PreparedUpload {
  archive: boolean; defaultFolder: string; files: PlannedUploadFile[]; rawFiles: { path: string; size: number }[]
  skipped: UploadSkipped[]; audioCount: number; totalBytes: number; coverFile: File | null; coverName: string
  warnings: string[]; error: string
}

const audioExts = new Set(['.flac', '.m4a', '.m4b', '.mp3', '.ogg', '.oga', '.opus', '.wav', '.aiff', '.aif', '.wma'])
const imageExts = new Set(['.jpg', '.jpeg', '.png', '.gif', '.webp', '.bmp', '.avif'])
const systemDirs = new Set(['$recycle.bin', '#snapshot', '@recycle', '@eadir', '@recently-snapshot', 'lost+found'])
const discFolderRe = /^(cd|disc|disk)\s*\d+$/i, defaultCoverNames = ['cover.*', 'folder.*', 'front.*']
const maxFiles = 500, maxRawEntries = 2000, maxTotalBytes = 10 * 1024 * 1024 * 1024, utf8 = new TextEncoder()

const dotEntry = (s: string) => s.startsWith('.') && s !== '.' && s !== '..' && !s.startsWith('..')
const relPath = (f: File) => (f as File & { webkitRelativePath?: string }).webkitRelativePath || f.name
const extOf = (p: string) => { const b = p.split('/').pop() ?? '', d = b.lastIndexOf('.'); return d > 0 ? b.slice(d).toLowerCase() : '' }

export const emptySelection = (error = ''): PreparedUpload => ({
  archive: false, defaultFolder: '', files: [], rawFiles: [], skipped: [],
  audioCount: 0, totalBytes: 0, coverFile: null, coverName: '', warnings: [], error,
})

function simpleGlobMatch(pattern: string, name: string): boolean {
  const p = pattern.toLowerCase(), esc = (c: string) => (/[.+^${}()|[\]\\]/.test(c) ? `\\${c}` : c)
  let re = '^'
  for (let i = 0; i < p.length; i++) {
    const ch = p[i]!
    if (ch === '*') re += '[^/]*'
    else if (ch === '?') re += '[^/]'
    else if (ch === '\\') { if (++i >= p.length) return false; re += esc(p[i]!) }
    else if (ch === '[') {
      let j = i + 1, cls = '['
      if (p[j] === '^') { cls += '^'; j++ }
      if (j < p.length && p[j] === ']') { cls += '\\]'; j++ }
      while (j < p.length && p[j] !== ']') {
        if (p[j] === '\\' && ++j >= p.length) return false
        cls += p[j] === '\\' || p[j] === '[' ? `\\${p[j]}` : p[j]!
        j++
      }
      if (j >= p.length || cls === '[' || cls === '[^') return false
      re += `${cls}]`; i = j
    } else re += esc(ch)
  }
  try { return new RegExp(`${re}$`).test(name.toLowerCase()) } catch { return false }
}

function promotedCoverTarget(patterns: string[], ext: string): string {
  if (!patterns.length) return ''
  const def = `cover${ext}`
  if (patterns.some((p) => simpleGlobMatch(p, def))) return def
  for (const raw of patterns) {
    const p = raw.trim().toLowerCase()
    if (!p || p.includes('/') || p.includes('\\')) continue
    const stem = p.endsWith('.*') ? p.slice(0, -2) : ''
    const cand = stem && !/[*?[\]]/.test(stem) && !dotEntry(stem) && stem !== '.' && stem !== '..'
      ? `${stem}${ext}`
      : !p.endsWith('.*') && !/[*?[\]]/.test(p) && extOf(p) === ext && !dotEntry(p) ? p : ''
    if (cand && cand !== 'shelf.txt' && cand !== '.ndignore' && simpleGlobMatch(p, cand)) return cand
  }
  return ''
}

function skipReason(segs: string[]): string | null {
  if (segs[0]?.toLowerCase() === '__macosx' || segs.some((s) => s.startsWith('._'))) return 'macOS metadata'
  const base = segs[segs.length - 1]!.toLowerCase()
  if (base === '.ds_store' || base === 'thumbs.db' || base === 'desktop.ini') return 'System file'
  if (base === 'shelf.txt') return 'Reserved by Shelf'
  if (base === '.ndignore') return 'Reserved by Navidrome'
  if (segs.some(dotEntry)) return 'Hidden file'
  return extOf(base) === '.mp4' ? 'MP4 is not audio in Shelf' : null
}

export function validateFolderName(raw: string): string {
  const name = raw.trim()
  if (!name) return 'Folder name is required'
  if (utf8.encode(name).length > 240) return 'Folder name is too long'
  if (name === '.' || name === '..' || dotEntry(name)) return "Folder name can't start with a single dot"
  if (name.includes('/') || name.includes('\\')) return "Folder name can't include slashes"
  if (/[\x00-\x1f\x7f]/.test(name)) return 'Folder name contains invalid characters'
  if (systemDirs.has(name.toLowerCase())) return 'Folder name is reserved'
  return discFolderRe.test(name) ? "Folder name can't be a disc folder like CD 1" : ''
}

export const collectInputFiles = (list: FileList | File[]): PickedEntry[] => Array.from(list, (file) => ({ file, path: relPath(file) }))

interface FsEntry {
  isFile: boolean; isDirectory: boolean; name: string
  file?: (ok: (f: File) => void, err: (e: unknown) => void) => void
  createReader?: () => { readEntries: (ok: (entries: FsEntry[]) => void, err: (e: unknown) => void) => void }
}

async function walkEntry(entry: FsEntry, prefix: string, out: PickedEntry[]): Promise<void> {
  const path = prefix ? `${prefix}/${entry.name}` : entry.name
  if (entry.isFile && entry.file) { out.push({ file: await new Promise<File>((ok, err) => entry.file!(ok, err)), path }); return }
  if (!entry.isDirectory || !entry.createReader) return
  for (const r = entry.createReader(); ;) {
    const batch = await new Promise<FsEntry[]>((ok, err) => r.readEntries(ok, err))
    if (!batch.length) break
    for (const child of batch) await walkEntry(child, path, out)
  }
}

export async function collectDropFiles(dt: DataTransfer): Promise<PickedEntry[]> {
  // Snapshot DataTransfer synchronously before awaiting because browsers lock drag data once drop yields.
  const items = dt.items ? Array.from(dt.items) : [], fallback = dt.files ? Array.from(dt.files) : []
  const pending: ({ entry: FsEntry } | { file: File })[] = []
  for (const item of items) {
    const entry = (item as DataTransferItem & { webkitGetAsEntry?: () => unknown }).webkitGetAsEntry?.() as FsEntry | null | undefined
    if (entry) pending.push({ entry })
    else { const file = item.getAsFile?.(); if (file) pending.push({ file }) }
  }
  if (!pending.length) return collectInputFiles(fallback)
  const out: PickedEntry[] = []
  for (const step of pending) {
    if ('entry' in step) await walkEntry(step.entry, '', out)
    else out.push({ file: step.file, path: relPath(step.file) })
  }
  return out
}

export function prepareSelection(entries: PickedEntry[], coverNames?: string[]): PreparedUpload {
  let defaultFolder = ''
  const fail = (error: string, extra?: Partial<PreparedUpload>): PreparedUpload => ({ ...emptySelection(error), defaultFolder, ...extra })
  if (!entries.length) return fail('Select at least one audio file or a ZIP archive')
  if (entries.length > maxRawEntries) return fail(`An album upload can inspect at most ${maxRawEntries} entries`)
  if (entries.length === 1 && extOf(entries[0]!.path) === '.zip') {
    const { file } = entries[0]!
    if (file.size <= 0) return fail('ZIP archive is empty', { archive: true })
    if (file.size > maxTotalBytes) return fail('ZIP archive exceeds the 10 GB upload limit', { archive: true })
    return { ...emptySelection(), archive: true, defaultFolder: file.name.replace(/\.zip$/i, '').trim(), totalBytes: file.size, files: [{ file, sourcePath: file.name, destPath: file.name, audio: false, coverPromoted: false }], rawFiles: [{ path: file.name, size: file.size }] }
  }

  const split = entries.map((e) => ({ file: e.file, segs: e.path.replace(/^\/+/, '').split('/').filter(Boolean) }))
  if (split.every((x) => x.segs.length >= 2 && x.segs[0] === split[0]!.segs[0])) defaultFolder = split[0]!.segs[0]!
  const files: PlannedUploadFile[] = [], rawFiles: { path: string; size: number }[] = [], skipped: UploadSkipped[] = []
  const seen = new Set<string>(), seenRoot = new Set<string>(), seenDirs = new Map<string, string>()
  let audioCount = 0, totalBytes = 0, hasCue = false

  for (const item of split) {
    const segs = defaultFolder ? item.segs.slice(1) : item.segs, rel = segs.join('/')
    if (!segs.length || segs.some((s) => !s || s === '.' || s === '..' || s.includes('\\') || /[\x00-\x1f\x7f]/.test(s))) return fail(`Invalid file path: ${rel || item.file.name}`)
    rawFiles.push({ path: rel, size: item.file.size })
    const reason = skipReason(segs)
    if (reason) { skipped.push({ path: rel, reason }); continue }
    if (segs.length > 2) return fail(`Nested subfolders deeper than one level are not supported: ${rel}`)
    if (segs.length === 2 && systemDirs.has(segs[0]!.toLowerCase())) return fail(`Subfolder name is reserved: ${segs[0]}`)
    if (files.length >= maxFiles) return fail(`An album upload can hold at most ${maxFiles} files`)
    if (totalBytes + item.file.size > maxTotalBytes) return fail('Album exceeds the 10 GB upload limit')
    const key = rel.toLowerCase()
    if (seen.has(key) || (segs.length === 1 && seenDirs.has(key))) return fail(`Duplicate file name: ${rel}`)
    if (segs.length === 1) seenRoot.add(key)
    else {
      const dirKey = segs[0]!.toLowerCase(), prevDir = seenDirs.get(dirKey)
      if (seenRoot.has(dirKey)) return fail(`Duplicate file name: ${rel}`)
      if (prevDir !== undefined && prevDir !== segs[0]!) return fail(`Inconsistent subfolder name: ${segs[0]}`)
      seenDirs.set(dirKey, segs[0]!)
    }
    seen.add(key)
    const ext = extOf(rel), audio = audioExts.has(ext)
    if (audio) audioCount++
    if (ext === '.cue') hasCue = true
    totalBytes += item.file.size
    files.push({ file: item.file, sourcePath: rel, destPath: rel, audio, coverPromoted: false })
  }

  files.sort((a, b) => a.sourcePath.localeCompare(b.sourcePath, undefined, { numeric: true }))
  if (audioCount === 0) return fail('No supported audio files found', { skipped })
  const warnings = hasCue && audioCount === 1 ? ['CUE sheets are not split. Shelf will upload 1 audio track.'] : []
  const patterns = coverNames === undefined ? defaultCoverNames : coverNames
  const rootImages: number[] = [], rootPromo: number[] = []
  files.forEach((f, i) => {
    const ext = f.destPath.includes('/') ? '' : extOf(f.destPath)
    if (imageExts.has(ext)) { rootImages.push(i); if (ext === '.jpg' || ext === '.jpeg' || ext === '.png') rootPromo.push(i) }
  })
  rootImages.sort((i, j) => (files[i]!.destPath < files[j]!.destPath ? -1 : files[i]!.destPath > files[j]!.destPath ? 1 : 0))

  let coverFile: File | null = null, coverName = ''
  for (const p of patterns) {
    const idx = rootImages.find((i) => simpleGlobMatch(p, files[i]!.destPath))
    if (idx !== undefined) { coverFile = files[idx]!.file; coverName = files[idx]!.destPath; break }
  }
  if (!coverFile && rootPromo.length === 1) {
    const f = files[rootPromo[0]!]!, target = promotedCoverTarget(patterns, extOf(f.destPath) === '.png' ? '.png' : '.jpg')
    if (target && !seen.has(target) && !seenDirs.has(target)) { f.destPath = target; f.coverPromoted = true; coverFile = f.file; coverName = target }
  }
  return { archive: false, defaultFolder, files, rawFiles, skipped, audioCount, totalBytes, coverFile, coverName, warnings, error: '' }
}

export const uploadMeterCells = (done: number, total: number) => {
  const t = Math.max(total, 1)
  return t <= 40 ? { done: Math.min(done, t), total: t } : { done: Math.min(40, Math.round((done / t) * 40)), total: 40 }
}

export function useFileDrop(disabled: () => boolean, onDrop: (dt: DataTransfer) => unknown) {
  const depth = ref(0), hasFiles = (e: DragEvent) => !!e.dataTransfer?.types.includes('Files')
  return {
    dragging: computed(() => depth.value > 0),
    on: {
      dragenter(e: DragEvent) { if (!hasFiles(e)) return; e.preventDefault(); if (!disabled()) depth.value++ },
      dragover(e: DragEvent) { if (hasFiles(e)) e.preventDefault() },
      dragleave() { depth.value = Math.max(0, depth.value - 1) },
      drop(e: DragEvent) { depth.value = 0; if (!hasFiles(e)) return; e.preventDefault(); if (!disabled()) void onDrop(e.dataTransfer!) },
    },
  }
}
