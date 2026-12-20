import type { ChangeFile, LibraryChange } from '../api/types'
import { baseName } from './async'
import { runTitle } from './bulk'
import { count, size } from './format'

export const stateWord = (c: LibraryChange) =>
  c.undone ? 'Undone' : c.state === 'partial' ? 'Partial' : c.state === 'failed' ? 'Failed' : c.kind === 'delete' ? (c.state === 'done' ? 'Deleted' : 'Deleting') : c.kind === 'upload' ? 'Uploaded' : (c.state === 'done' ? 'Saved' : 'Saving')
export const stateClass = (c: LibraryChange) => (c.undone ? 'canceled' : c.state === 'done' || c.state === 'partial' || c.state === 'failed' ? c.state : 'run')
export const reversible = (c: LibraryChange) => c.kind !== 'delete' && c.kind !== 'upload' && (c.state === 'done' || c.state === 'partial')
export const changeTitle = (c: LibraryChange) => (c.run ? runTitle(c.run.fixes) : c.kind === 'delete' ? 'Delete' : c.kind === 'upload' ? 'Upload' : c.tags === 0 && c.cover ? 'Save: cover' : 'Save')
export const changeTags = (c: LibraryChange) => (c.kind === 'delete' || c.kind === 'upload' ? '' : c.tags > 0 && c.cover ? `${c.tags} · Cover` : c.cover ? 'Cover' : String(c.tags))
export const changeTagWords = (c: LibraryChange) => (c.kind === 'delete' || c.kind === 'upload' ? '' : c.cover ? changeTags(c) : count(c.tags, 'tag'))
export const keyWord = (c: LibraryChange) => `${c.undone ? 'Redo' : 'Undo'}${c.run ? ' run' : ''}`
export const runNote = (c: LibraryChange) => !c.run ? '' : `${c.undone ? 'Redoes' : 'Undoes'} the run on ${c.run.albums === 1 ? 'its album' : `all ${c.run.albums} albums`}.`
export const undoSlot = (c: LibraryChange) => c.kind !== 'delete' && c.kind !== 'upload' && c.state !== 'failed'

export function slotWords(c: LibraryChange, files: ChangeFile[] = []): string {
  const tracks = files.filter((f) => f.kind === 'audio').length
  if (c.state === 'queued' || c.state === 'writing') return (tracks > 0 ? `Saving ${count(tracks, 'file')}` : 'Saving').toUpperCase()
  if (c.run) return `Run on ${count(c.run.albums, 'album')}`.toUpperCase()
  if (c.tags === 0) return c.cover ? 'COVER' : count(0, 'tag').toUpperCase()
  if (c.cover) return `${count(c.tags, 'tag')} and cover`.toUpperCase()
  return (tracks > 0 ? `${count(c.tags, 'tag')} on ${count(tracks, 'track')}` : count(c.tags, 'tag')).toUpperCase()
}

export interface HistoryLine { track: string; key: string; before: string; after: string }
const deepName = (path: string) => path.split('/').slice(-2).join('/')
export function historyLines(files: ChangeFile[], run = false): HistoryLine[] {
  const label = run ? deepName : baseName, audio = files.filter((f) => f.kind === 'audio')
  const groups = new Map<string, { key: string; before: string; after: string; paths: string[] }>()
  for (const f of audio) for (const k of f.keys) {
    const before = k.before.join(', '), after = k.after.join(', '), id = JSON.stringify([k.key, before, after])
    const g = groups.get(id) ?? { key: k.key, before, after, paths: [] }; g.paths.push(f.path); groups.set(id, g)
  }
  const lines: HistoryLine[] = []
  for (const g of groups.values()) {
    if (g.paths.length === audio.length && audio.length > 1) lines.push({ track: 'All tracks', key: g.key, before: g.before, after: g.after })
    else for (const p of g.paths) lines.push({ track: label(p), key: g.key, before: g.before, after: g.after })
  }
  if (audio.some((f) => f.cover_before !== f.cover_after) || files.some((f) => f.kind === 'cover')) lines.push({ track: 'All tracks', key: 'Cover', before: '', after: 'Changed' })
  return lines
}

export interface DeletedLine { label: string; value: string }
const navidromeWords: Record<string, string> = {
  waiting: 'Waiting for its scan', purges: 'Forgets missing files by itself', off: 'Not set up in Shelf',
  none: "Its scan marked no track missing. Remove the tracks on Navidrome's Missing Files page.",
  failed: "Didn't answer. Remove the tracks on Navidrome's Missing Files page.",
}
export function deletedLines(c: LibraryChange): DeletedLine[] {
  const d = c.deleted; if (!d) return []
  const lines: DeletedLine[] = [{ label: 'Folder', value: c.folder }, { label: 'Files', value: `${count(d.files, 'file')}, ${size(d.bytes)}` }]
  if (d.albums.length > 0) lines.push({ label: 'Also', value: d.albums.map((a) => `${a.title} by ${a.artist}`).join('; ') })
  if (d.forgot > 0) lines.push({ label: 'Downloads', value: d.forgot === 1 ? '1 item downloads again' : `${d.forgot} items download again` })
  const nav = d.navidrome === 'removed' ? `Forgot ${count(d.navidrome_tracks, 'track')}` : navidromeWords[d.navidrome]
  if (nav) lines.push({ label: 'Navidrome', value: nav })
  return lines
}

export function uploadedLines(c: LibraryChange): DeletedLine[] {
  const u = c.uploaded; if (!u) return []
  const filePart = u.files === u.audio_files ? count(u.audio_files, 'track') : `${count(u.audio_files, 'track')}, ${count(u.files, 'file')}`
  const lines: DeletedLine[] = [{ label: 'Folder', value: c.folder }, { label: 'Files', value: `${filePart}, ${size(u.bytes)}` }]
  if (u.archive) lines.push({ label: 'Archive', value: u.archive })
  if (u.cover_promoted) lines.push({ label: 'Cover', value: u.cover_promoted })
  if (u.skipped > 0) lines.push({ label: 'Skipped', value: count(u.skipped, 'file') })
  return lines
}
