import type { Acceptance, Decision, MemoryEvidence, Op, OpDecision, OpName, Preview, ProposalDetail, ProposalEvent, ProposalState, ProposalSummary } from '../api/agents'
import { baseName, sameList } from './async'
import { fieldLabel } from './tags'

export const previewCounts = (preview: Preview) => ({
  files: preview.files.filter((f) => f.keys.length > 0 || f.cover_before !== f.cover_after).length,
  tags: preview.files.reduce((n, f) => n + f.keys.length, 0),
  folder: preview.folder.filter((f) => f.before !== f.after).length,
})
export const fieldGroups = { artists: 'Artists', release: 'Release', credits: 'Credits', tracks: 'Tracks', ids: 'MusicBrainz IDs', artwork: 'Artwork', other: 'Other tags' }
export function fieldGroup(op: Op): keyof typeof fieldGroups {
  if (op.type === 'cover') return 'artwork'
  const key = (op.field ?? op.tag_key ?? '').toLowerCase().replace(/[ _-]/g, '')
  if (/^(musicbrainz)?(album)?artists?(sort|id)?$/.test(key)) return 'artists'
  if (key.startsWith('musicbrainz')) return 'ids'
  if (/^(composer|lyricist|writer|producer|engineer|mixer|remixer|arranger|conductor|performer|djmixer)s?(sort)?$/.test(key) || key === 'recordingdate') return 'credits'
  if (/^(title|track(number|total)?|totaltracks|disc(number|total|subtitle)?|totaldiscs|isrc|.*lyrics|bpm|replaygaintrack.*)$/.test(key)) return 'tracks'
  if (/^(album.*|original(date|year)|release.*|date|year|genre|style|mood|label|publisher|catalog(number|no)|barcode|compilation|media|copyright|script|language|replaygainalbum.*)$/.test(key)) return 'release'
  return 'other'
}
export function trackLabel(d: ProposalDetail, trackId: number): string {
  const f = d.live?.preview?.files.find((x) => x.track_id === trackId) ?? d.current.preview?.files.find((x) => x.track_id === trackId)
  if (f) return baseName(f.path)
  const b = d.current.base.find((x) => x.track_id === trackId)
  return b?.path ? baseName(b.path) : `Track ${trackId}`
}
export const opLabel = (op: Pick<OpName, 'id' | 'type' | 'field' | 'tag_key' | 'action'>) =>
  op.type === 'cover' ? (op.action === 'remove' ? 'Remove cover' : 'Replace cover') : op.field ? fieldLabel(op.field) : (op.tag_key ?? op.id)
export function opName(ops: Op[], id: string, decisions: OpDecision[] = []): string {
  const op = ops.find((item) => item.id === id)
  if (op) return opLabel(op)
  const d = decisions.find((item) => item.id === id)
  return d && (d.type === 'cover' || d.field || d.tag_key) ? opLabel(d) : fieldLabel(id)
}
export function wasLine(before: (string[] | undefined)[]): string {
  const known = before.filter((v): v is string[] => !!v)
  if (!known.length) return ''
  return known.some((v) => !sameList(v, known[0]!)) ? 'Was different on each track' : known[0]!.length ? `Was ${known[0]!.join(' / ')}` : 'Was empty'
}
export const isLong = (op: Op) => op.type === 'tag' && /lyrics/i.test(op.field ?? op.tag_key ?? '')
export const stateWord = (p: Pick<ProposalSummary, 'state' | 'changes_requested'>) =>
  p.state === 'withdrawn' ? 'Withdrawn' : p.state === 'reviewed' ? 'Reviewed' : p.changes_requested ? 'Changes requested' : 'Pending'
export const stateClass = (s: ProposalState, changesRequested = false) =>
  s === 'withdrawn' ? 'canceled' : s === 'reviewed' ? 'done' : changesRequested ? 'partial' : 'queued'

const decisions: Record<Decision, [string, string]> = { pending: ['Pending', 'queued'], accepted: ['Accepted', 'done'], declined: ['Declined', 'failed'], superseded: ['Superseded', 'skipped'] }
export const decisionWord = (d: Decision) => decisions[d][0]
export const decisionClass = (d: Decision) => decisions[d][1]
export const summaryText = (s: ProposalSummary['summary']) => (['pending', 'accepted', 'declined', 'superseded'] as const).filter((k) => s[k] > 0).map((k) => `${s[k]} ${k}`).join(' · ')

const outcomeMap: Record<string, [string, string]> = { done: ['Written', 'done'], partial: ['Partly written', 'partial'], failed: ['Failed', 'failed'], writing: ['Writing', 'run'], undone: ['Undone', 'canceled'], expired: ['Left the history', 'canceled'] }
const outcomeKey = (a: Acceptance) => (a.outcome.expired ? 'expired' : a.outcome.undone ? 'undone' : (a.outcome.state ?? ''))
export const outcomeWord = (a: Acceptance) => outcomeMap[outcomeKey(a)]?.[0] ?? 'Queued'
export const outcomeClass = (a: Acceptance) => outcomeMap[outcomeKey(a)]?.[1] ?? 'queued'

const eventWords: Record<string, string> = {
  proposal_created: 'proposed', proposal_revised: 'revised the proposal', proposal_edited: 'edited values',
  proposal_withdrawn: 'withdrew the proposal', comment: 'commented', changes_requested: 'requested changes',
  accepted: 'accepted', declined: 'declined', outcome: 'reported the outcome',
}
export function eventLine(e: ProposalEvent, ops: Op[] = [], decisions: OpDecision[] = []): string {
  const actor = e.actor_kind === 'system' ? 'Shelf' : e.actor || (e.actor_kind === 'agent' ? 'Agent' : 'Unknown')
  const what = eventWords[e.kind] ?? e.kind.replace(/_/g, ' '), data = e.data ?? {}
  if (e.kind === 'proposal_revised' || e.kind === 'proposal_edited') return `${actor} ${what}: revision ${String(data.from ?? '?')} to ${String(data.to ?? '?')}`
  if (e.kind === 'outcome') return `${actor}: change ${String(data.change_id ?? '')} ${String(data.state ?? '')}${data.undone ? ', undone' : ''}`
  const names = Array.isArray(data.ops) ? ` ${(data.ops as string[]).map((id) => opName(ops, id, decisions)).join(', ')}` : ''
  return `${actor} ${what}${names}`
}
export const decidedLine = (op: OpDecision) => op.decision === 'pending' || !op.decided_by ? '' : `${decisionWord(op.decision)} by ${op.decided_by}${op.decided_rev ? ` at revision ${op.decided_rev}` : ''}`
export const evidenceText = (e: MemoryEvidence) => e.proposal != null ? `Proposal ${e.proposal}` : e.event != null ? `Event ${e.event}` : e.change != null ? `Library change ${e.change}` : e.note ?? JSON.stringify(e)
export const coverSrc = (hash: string) => (hash ? `/api/library/covers/${encodeURIComponent(hash)}` : '')
export function shortPaths(paths: string[]): Record<string, string> {
  const unique = [...new Set(paths)], split = unique.map((p) => p.split('/').filter(Boolean)), depth = new Array<number>(unique.length).fill(1)
  let groups = [unique.map((_, i) => i)]
  for (let k = 1; groups.length; k++) {
    const next: number[][] = []
    for (const group of groups) {
      const buckets = new Map<string, number[]>()
      for (const idx of group) {
        const segs = split[idx]!, key = segs.length ? segs.slice(-k).join('/') : unique[idx]!
        const b = buckets.get(key); if (b) b.push(idx); else buckets.set(key, [idx])
      }
      for (const b of buckets.values()) if (b.length > 1 && b.some((idx) => split[idx]!.length > k)) { for (const idx of b) depth[idx] = k + 1; next.push(b) }
    }
    groups = next
  }
  return Object.fromEntries(unique.map((p, i) => [p, split[i]!.length ? split[i]!.slice(-depth[i]!).join('/') : p]))
}
