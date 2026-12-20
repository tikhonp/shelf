import type { LibrarySource } from '../api/types'
import { longMonths } from './format'

function day(time?: string): string {
  if (!time) return ''
  const d = new Date(time)
  return Number.isNaN(d.getTime()) ? '' : `${d.getDate()}\u00a0${longMonths[d.getMonth()]}\u00a0${d.getFullYear()}`
}

export function sourceWords(s: LibrarySource): string {
  if (!s.id) return 'No known source'
  if (s.id === 'upload') return 'Uploaded to Shelf'
  const when = day(s.at) ? ` on ${day(s.at)}` : ''
  const map: Record<string, string> = {
    download: `Downloaded from ${s.name}${when}`,
    import: `From ${s.name}, in the old bot's history`,
    file: `Downloaded from ${s.name}${when}, says its shelf.txt`,
    folder: `From ${s.name}, going by its folder`,
  }
  return (s.by && map[s.by]) || s.name
}
