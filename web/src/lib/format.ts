import type { DownloadStatus } from '../api/types'

const pad = (n: number) => String(n).padStart(2, '0')
const hms = (s: number, padFirst: boolean) => {
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), sec = pad(s % 60)
  return h > 0 ? `${padFirst ? pad(h) : h}:${pad(m)}:${sec}` : `${padFirst ? pad(m) : m}:${sec}`
}
export const duration = (seconds?: number) => (!seconds || seconds < 0 ? '' : hms(Math.round(seconds), false))
export const elapsed = (seconds: number) => hms(Math.max(0, Math.floor(seconds)), true)
export function took(from: string | null, to: string | null): string {
  if (!from || !to) return '—'
  const s = Math.max(0, Math.round((Date.parse(to) - Date.parse(from)) / 1000))
  return s < 60 ? `${s}s` : s < 3600 ? `${Math.floor(s / 60)}m ${pad(s % 60)}s` : `${Math.floor(s / 3600)}h ${pad(Math.floor((s % 3600) / 60))}m`
}
export const size = (bytes: number) => !bytes || bytes <= 0 ? '—' : bytes < 1e6 ? `${Math.max(1, Math.round(bytes / 1e3))} KB` : bytes < 1e9 ? `${Math.round(bytes / 1e6)} MB` : `${(bytes / 1e9).toFixed(1)} GB`
export const plural = (n: number, word: string) => `${n} ${word}${n === 1 ? '' : 's'}`
export const count = plural
export function ago(time: string, now: number): string {
  const s = Math.floor((now - Date.parse(time)) / 1000)
  return s < 60 ? 'just now' : s < 3600 ? `${plural(Math.floor(s / 60), 'minute')} ago` : s < 86400 ? `${plural(Math.floor(s / 3600), 'hour')} ago` : `${plural(Math.floor(s / 86400), 'day')} ago`
}
export const clock = (time: Date | string | number) => { const d = new Date(time); return `${pad(d.getHours())}:${pad(d.getMinutes())}` }
export const clockSeconds = (time: string | null) => (!time ? '—' : `${clock(time)}:${pad(new Date(time).getSeconds())}`)
export const longMonths = ['January', 'February', 'March', 'April', 'May', 'June', 'July', 'August', 'September', 'October', 'November', 'December']
const weekdays = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday']
export const finishedAt = (time: string | null, now: number) => { if (!time) return '—'; const d = new Date(time); return d.toDateString() === new Date(now).toDateString() ? clock(d) : `${d.getDate()} ${longMonths[d.getMonth()]!.slice(0, 3)}` }
export const releaseDate = (date?: string) => { const m = date?.match(/^(\d{4})-(\d{2})-(\d{2})/); return m ? `${Number(m[3])} ${longMonths[Number(m[2]) - 1]} ${m[1]}` : (date ?? '') }
export const longDate = (time: string) => { const d = new Date(time); return Number.isNaN(d.getTime()) ? '' : `${weekdays[d.getDay()]} ${d.getDate()} ${longMonths[d.getMonth()]} ${d.getFullYear()}, ${clock(d)}` }
export const shortDay = (time: string) => new Date(time).toLocaleDateString('en-GB', { day: 'numeric', month: 'short' })

const results: Record<DownloadStatus, string> = { queued: 'Queued', running: 'Downloading', done: 'Done', partial: 'Done with errors', failed: 'Failed', canceled: 'Canceled', skipped: 'Skipped' }
export const resultWord = (status: DownloadStatus) => results[status]
export interface DownloadCounts { status: DownloadStatus; tracks_done: number; tracks_total: number; tracks_failed: number; tracks_unavailable: number; error?: string }
export const isIncompleteOnly = (d: Pick<DownloadCounts, 'status' | 'tracks_failed' | 'tracks_unavailable' | 'error'>) =>
  d.status === 'partial' && d.tracks_unavailable > 0 && d.tracks_failed === 0 && !d.error
export const downloadResultWord = (d: Pick<DownloadCounts, 'status' | 'tracks_failed' | 'tracks_unavailable' | 'error'>) => isIncompleteOnly(d) ? 'Incomplete' : results[d.status]
export const partialSummary = (d: Pick<DownloadCounts, 'tracks_done' | 'tracks_total' | 'tracks_failed' | 'tracks_unavailable'>) => [
  `${d.tracks_done} of ${d.tracks_total} tracks`, d.tracks_failed > 0 && d.tracks_unavailable > 0 ? `${d.tracks_failed} failed` : '', d.tracks_unavailable > 0 ? `${d.tracks_unavailable} unavailable` : '',
].filter(Boolean).join(' · ')
export const originWord = (origin: string, user = '') => origin === 'web' ? 'Web' : origin === 'telegram' ? (user ? `@${user}` : 'Telegram') : origin === 'cli' ? 'Shell' : origin
const kinds: Record<string, string> = { album: 'Album', track: 'Track', playlist: 'Playlist', artist: 'Artist', label: 'Label' }
export const kindWord = (kind: string) => kinds[kind] ?? kind
