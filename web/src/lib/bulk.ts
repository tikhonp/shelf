import type { RunLine, RunProgress, RunSummary } from '../api/types'
import { count } from './format'
import { issueName } from './tags'

export const bulkFixes = ['no_releasedate', 'values_differ', 'tags_disagree', 'various_artists', 'replaygain']
export const fixName = (fix: string) => (fix === 'replaygain' ? 'ReplayGain' : issueName(fix))
const fixCount = (n: number) => `${n} ${n === 1 ? 'fix' : 'fixes'}`
export const runTitle = (fixes: string[]) => (fixes.length === 1 ? `Run: ${fixName(fixes[0]!)}` : `Run: ${fixCount(fixes.length)}`)
export const runSub = (r: RunSummary) => `${count(r.albums, 'album')} · ${count(r.files, 'file')}`

export function lineText(l: RunLine): string {
  if (l.state === 'skipped' || l.state === 'failed') return `${l.album}: ${l.state}, ${l.message}`
  if (l.files === 0) return `${l.album}: ${l.message || 'nothing to change'}`
  return l.fixes > 0 ? `${l.album}: ${fixCount(l.fixes)}, ${count(l.files, 'file')}` : `${l.album}: ${count(l.files, 'file')}`
}

export const backupWords = (size: string) => `This run rewrites up to ${size}. Incremental backups will copy these files again.`

export function meterCells(r: Pick<RunProgress, 'total' | 'done' | 'skipped' | 'failed'>) {
  const total = Math.min(r.total, 40), scale = r.total > 0 ? total / r.total : 0
  return { total, done: Math.floor(r.done * scale), failed: Math.floor((r.skipped + r.failed) * scale) }
}

export const ended = (r: Pick<RunProgress, 'state'>) => r.state !== 'queued' && r.state !== 'writing'
