import type { LibraryIssue, LibraryTrack, Suggestion, Suggestions, TagKey } from '../api/types'
import { sameList } from './async'

export type Target = string
export const keyTarget = (key: string): Target => `key:${key}`
export interface Staged { values: string[]; anchor?: string }
export type Stage = Record<number, Record<Target, Staged>>
export interface MainField { field: string; label: string; perTrack?: boolean; multi?: boolean; flag?: boolean; choices?: string[] }
export interface FieldView { values: string[]; mixed: boolean; staged: boolean; was: { values: string[]; mixed: boolean } | null; readOnly: boolean }
export interface CoverEdit { upload?: string; delete?: boolean }
export interface SaveBody { tracks: { id: number; revision: string; edits: { field?: string; key?: string; values: string[]; anchor?: string }[] }[]; confirm: string[]; cover?: CoverEdit }
export interface Offers { shown: Suggestion[]; rivals: Suggestion[]; held: string }
export interface KnownField { name: string; key: string; multi: boolean }
export interface TagRow { key: string; group: 'standard' | 'extended'; target: Target; fields: string[]; perTrack: boolean; multi: boolean; custom: boolean }

export const releaseTypes = [
  'album', 'single', 'ep', 'broadcast', 'other',
  'compilation', 'soundtrack', 'spokenword', 'interview', 'audiobook', 'audio drama', 'live', 'remix', 'dj-mix', 'mixtape/street', 'demo', 'field recording',
]
const typeNames: Record<string, string> = { ep: 'EP', spokenword: 'Spoken word', 'dj-mix': 'DJ-mix', 'mixtape/street': 'Mixtape/Street', none: 'No release type' }
const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1)
export const releaseTypeName = (t: string) => typeNames[t] ?? (releaseTypes.includes(t) ? cap(t) : t)

export const mainFields: MainField[] = [
  { field: 'title', label: 'Title', perTrack: true }, { field: 'artist', label: 'Artist' },
  { field: 'artists', label: 'Artists', multi: true }, { field: 'album', label: 'Album' },
  { field: 'albumartist', label: 'Album Artist' }, { field: 'albumartists', label: 'Album artists', multi: true },
  { field: 'track', label: 'Track', perTrack: true }, { field: 'disc', label: 'Disc' },
  { field: 'genre', label: 'Genre', multi: true }, { field: 'releasedate', label: 'Release date' },
  { field: 'originaldate', label: 'Original date' }, { field: 'recordingdate', label: 'Recording date' },
  { field: 'compilation', label: 'Compilation', flag: true }, { field: 'releasetype', label: 'Release type', multi: true, choices: releaseTypes },
]

const keyOf = (t: LibraryTrack, target: Target): TagKey | undefined =>
  target.startsWith('key:') ? (t.standard.find((k) => k.key === target.slice(4)) ?? t.extended.find((k) => k.key === target.slice(4))) : t.standard.find((k) => k.fields?.includes(target))
export const fileValues = (t: LibraryTrack, target: Target): string[] => keyOf(t, target)?.values ?? []
const rawFor = (t: LibraryTrack, target: Target) => keyTarget(keyOf(t, target)?.key ?? target.toUpperCase())
const stagedFor = (t: LibraryTrack, target: Target, stage: Stage): Staged | undefined =>
  stage[t.id]?.[target] ?? (target.startsWith('key:') ? undefined : stage[t.id]?.[rawFor(t, target)])
export const currentValues = (t: LibraryTrack, target: Target, stage: Stage): string[] => stagedFor(t, target, stage)?.values ?? fileValues(t, target)

const summary = (lists: string[][]) => { const first = lists[0] ?? [], mixed = lists.some((l) => !sameList(l, first)); return { values: mixed ? [] : first, mixed } }
export function fieldView(tracks: LibraryTrack[], target: Target, stage: Stage): FieldView {
  const staged = tracks.some((t) => stagedFor(t, target, stage))
  return { ...summary(tracks.map((t) => currentValues(t, target, stage))), staged, was: staged ? summary(tracks.map((t) => fileValues(t, target))) : null, readOnly: tracks.some((t) => keyOf(t, target)?.read_only) }
}

const put = (stage: Stage, id: number, edits: Record<Target, Staged>) => { if (Object.keys(edits).length) stage[id] = edits; else delete stage[id] }
export function stageEdit(stage: Stage, tracks: LibraryTrack[], target: Target, values: string[], anchor?: string): Stage {
  const next = { ...stage }
  for (const t of tracks) {
    const edits = { ...next[t.id] }
    if (sameList(fileValues(t, target), values)) delete edits[target]; else edits[target] = anchor ? { values, anchor } : { values }
    put(next, t.id, edits)
  }
  return next
}
export function revert(stage: Stage, tracks: LibraryTrack[], target: Target): Stage {
  const next = { ...stage }
  for (const t of tracks) { const edits = { ...next[t.id] }; delete edits[target]; if (!target.startsWith('key:')) delete edits[rawFor(t, target)]; put(next, t.id, edits) }
  return next
}
export function addValue(stage: Stage, tracks: LibraryTrack[], target: Target, value: string, anchor?: string): Stage {
  let next = stage
  for (const t of tracks) { const now = currentValues(t, target, next); if (!now.includes(value)) next = stageEdit(next, [t], target, [...now, value], anchor) }
  return next
}

const wholeLists = new Set(['artists', 'albumartists', 'releasetype'])
export function accept(stage: Stage, all: LibraryTrack[], scope: LibraryTrack[], s: Suggestion, multi: boolean): Stage {
  if (s.tracks) return all.reduce((n, t) => { const v = s.tracks![String(t.id)]; return v ? stageEdit(n, [t], s.field, v, s.anchor) : n }, stage)
  const values = s.values ?? []
  return multi && values.length === 1 && !wholeLists.has(s.field) ? addValue(stage, scope, s.field, values[0]!, s.anchor) : stageEdit(stage, scope, s.field, values, s.anchor)
}

const placeholder = (e: Staged) => e.values.length > 0 && e.values.every((v) => v === '')
export const changes = (stage: Stage) => new Set(Object.values(stage).flatMap((e) => Object.keys(e).filter((t) => !placeholder(e[t]!)))).size
export function saveBody(tracks: LibraryTrack[], stage: Stage, confirm: string[] = [], cover?: CoverEdit): SaveBody {
  const out: SaveBody = { tracks: [], confirm, ...(cover ? { cover } : {}) }
  for (const t of tracks) {
    const edits = Object.entries(stage[t.id] ?? {}).filter(([, e]) => !placeholder(e)).map(([target, e]) => ({
      ...(target.startsWith('key:') ? { key: target.slice(4) } : { field: target }),
      values: e.values.filter((v) => v !== ''), ...(e.anchor ? { anchor: e.anchor } : {}),
    }))
    if (edits.length > 0 || cover) out.tracks.push({ id: t.id, revision: t.revision, edits })
  }
  return out
}

export function suggestionsFor(s: Suggestions | null, target: Target, track: number | null): Suggestion[] {
  if (!s) return []
  const own = track === null ? [] : (s.tracks.find((t) => t.id === track)?.suggestions ?? [])
  return [...s.album.filter((x) => x.proposal), ...own, ...s.album.filter((x) => !x.proposal)]
    .filter((x) => x.field === target)
    .flatMap((x) => { if (!x.proposal || track === null) return [x]; const v = x.tracks?.[String(track)]; return v ? [{ ...x, values: v, tracks: { [String(track)]: v } }] : [] })
}
export function foldOffers(list: Suggestion[], locked: boolean, view: Pick<FieldView, 'values' | 'staged'>, multi: boolean): Offers {
  const held = view.values.join('\u0000'), plain = (x: Suggestion) => !x.proposal && !x.tracks
  const taken = view.staged && list.some((x) => plain(x) && (x.values ?? []).join('\u0000') === held), out: Offers = { shown: [], rivals: [], held }
  let regular = 0
  for (const x of list) {
    if (x.proposal) out.shown.push(x)
    else if (!x.tracks && (locked || (x.values ?? []).join('\u0000') === held)) continue
    else if (!multi && plain(x) && (view.staged ? taken : x.rival)) out.rivals.push(x)
    else if (regular++ < 3) out.shown.push(x)
  }
  return out
}
export const offersFor = (s: Suggestions | null, target: Target, track: number | null, locked: boolean, view: Pick<FieldView, 'values' | 'staged'>, multi: boolean) =>
  foldOffers(suggestionsFor(s, target, track), locked, view, multi)

function common(tracks: LibraryTrack[], target: Target): string[] | null {
  const seen = new Map<string, { values: string[]; n: number }>()
  for (const t of tracks) { const v = fileValues(t, target); if (!v.length) continue; const k = JSON.stringify(v), e = seen.get(k) ?? { values: v, n: 0 }; e.n++; seen.set(k, e) }
  return [...seen.values()].sort((a, b) => b.n - a.n)[0]?.values ?? null
}
function stageReleaseDate(stage: Stage, tracks: LibraryTrack[]): Stage {
  let next = stage, release = keyTarget('RELEASEDATE')
  for (const t of tracks) {
    if (fileValues(t, release).length > 0) continue
    const feeds = t.standard.find((k) => k.key !== 'RELEASEDATE' && k.fields?.includes('releasedate')), date = fileValues(t, keyTarget('DATE')), original = fileValues(t, keyTarget('ORIGINALDATE'))
    if (feeds) next = stageEdit(next, [t], release, feeds.values)
    else if (date.length > 0) { next = stageEdit(next, [t], release, date); if (original.length > 0) next = stageEdit(next, [t], keyTarget('DATE'), original) }
  }
  return next
}
export function fix(issue: LibraryIssue, tracks: LibraryTrack[], s: Suggestions | null, stage: Stage): Stage | null {
  const best = (field: string) => suggestionsFor(s, field, null)[0]; let next = stage
  if (issue.kind === 'no_releasedate') next = stageReleaseDate(stage, tracks)
  else if (issue.kind === 'various_artists') next = stageEdit(stage, tracks, 'compilation', ['1'])
  else if (issue.kind === 'values_differ') for (const f of issue.fields ?? []) { const v = best(f)?.values ?? common(tracks, f); if (v) next = stageEdit(next, tracks, f, v, best(f)?.anchor) }
  else if (issue.kind === 'tags_disagree') {
    for (const f of issue.fields ?? []) {
      const own = tracks.filter((t) => t.issues.some((i) => i.kind === 'tags_disagree' && i.fields?.includes(f))), b = best(f)
      if (b) next = accept(next, own, own, b, false)
      else for (const t of own) { const v = fileValues(t, f); if (v.length) next = { ...next, [t.id]: { ...next[t.id], [f]: { values: v } } } }
    }
  } else if (['missing_tag', 'two_releases', 'artist_split'].includes(issue.kind)) { for (const f of issue.fields ?? []) { const b = best(f); if (b) next = accept(next, tracks, tracks, b, false) } }
  else return null
  return next === stage ? null : next
}

const trackFields = new Set(['title', 'titlesort', 'track', 'lyrics', 'musicbrainz_trackid', 'musicbrainz_recordingid', 'replaygain_track_gain', 'replaygain_track_peak'])
export const longValue = 100
export const isLong = (values: string[]) => values.some((v) => v.length > longValue)
export const knownField = (known: KnownField[] | null, key: string) => known?.find((f) => f.key === key)

function rowOf(key: string, group: TagRow['group'], fields: string[], tracks: LibraryTrack[], stage: Stage, known: KnownField[] | null, custom: boolean, target?: Target): TagRow {
  const to = target ?? fields.find((f) => tracks.some((t) => keyOf(t, f)?.key === key)) ?? keyTarget(key)
  return {
    key, group, fields, custom, target: to,
    perTrack: key === 'ISRC' || key.startsWith('LYRICS') || fields.some((f) => trackFields.has(f)),
    multi: fields.some((f) => known?.find((k) => k.name === f)?.multi) || tracks.some((t) => (keyOf(t, keyTarget(key))?.values.length ?? 0) > 1 || currentValues(t, to, stage).length > 1),
  }
}
export function tagRows(tracks: LibraryTrack[], stage: Stage, known: KnownField[] | null, proposed: Target[] = []): TagRow[] {
  const rows = new Map<string, TagRow>(), groupOf = (key: string) => (!known || known.some((f) => f.key === key) ? 'standard' : 'extended')
  for (const group of ['standard', 'extended'] as const) for (const t of tracks) for (const k of t[group]) if (!rows.has(k.key)) rows.set(k.key, rowOf(k.key, group, k.fields ?? [], tracks, stage, known, false))
  for (const target of [...tracks.flatMap((t) => Object.keys(stage[t.id] ?? {})), ...proposed]) {
    if (target.startsWith('key:')) { const key = target.slice(4); if (!rows.has(key)) rows.set(key, rowOf(key, groupOf(key), [], tracks, stage, known, true)); continue }
    if ([...rows.values()].some((r) => r.fields.includes(target))) continue
    const name = known?.find((f) => f.name === target)?.key ?? target.toUpperCase()
    if (!rows.has(name)) rows.set(name, rowOf(name, 'standard', [target], tracks, stage, known, true, target))
  }
  return [...rows.values()]
}

const releaseId = /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/i
export const pastedRelease = (value: string) => releaseId.exec(value)?.[0].toLowerCase() ?? null
export const tagKey = (typed: string) => typed.trim().toUpperCase()
export const isGuide = (kind: string) => kind.startsWith('guide_')
export const wasText = (w?: { values: string[]; mixed?: boolean } | null) => (!w ? '' : w.mixed ? 'Was mixed' : w.values.length ? `Was ${w.values.join(', ')}` : 'Was empty')

const issuesMeta: Record<string, [string, (n: string) => string]> = {
  missing_tag: ['Missing required tag', (n) => `A track has no ${n}, so Navidrome shows a placeholder.`],
  split_album: ['Split album', () => 'Two albums in this folder share a name, and Navidrome shows them apart.'],
  values_differ: ['Values differ across tracks', (n) => `${n} differ across the tracks.`],
  tags_disagree: ['Tags disagree', (n) => `Two tags feed ${n} with different values.`],
  reissue_year: ['Navidrome shows a reissue year', () => 'Navidrome shows a year later than the original date. Choose the date you want in the date fields.'],
  no_releasedate: ['No RELEASEDATE', () => 'The fix adds the tag and keeps the year Navidrome shows.'],
  various_artists: ['Various Artists without the compilation flag', () => 'The album artist is Various Artists, and a track lacks the flag.'],
  artist_split: ['Wrong artist split', () => "The MusicBrainz artist IDs don't match the artists Navidrome splits from the tags."],
  two_releases: ['IDs from two releases', () => 'The tracks hold MusicBrainz IDs of two releases.'],
  no_cover: ['No cover', () => 'Open the cover to add one.'],
  bad_cover: ['Damaged cover', () => "ffmpeg can't read it. Repair stages a clean copy."],
  guide_albumartists: ['No ALBUMARTISTS', (n) => n], guide_replaygain: ['No ReplayGain', (n) => n],
}
export const issueName = (kind: string) => issuesMeta[kind]?.[0] ?? kind
export const issueDetail = (i: LibraryIssue) => { const n = (i.fields ?? []).map(fieldLabel).join(', '); return issuesMeta[i.kind]?.[1](n) ?? n }

const irregularFields: Record<string, string> = {
  djmixer: 'DJ mixer', albumversion: 'Album version', discsubtitle: 'Disc subtitle', bpm: 'BPM', catalognumber: 'Catalog number',
  explicitstatus: 'Explicit status', asin: 'ASIN', encodedby: 'Encoded by', encodersettings: 'Encoder settings', isrc: 'ISRC',
  movementname: 'Movement name', recordlabel: 'Record label', releasecountry: 'Release country', releasestatus: 'Release status',
  musicbrainz_albumartistid: 'MusicBrainz album artist ID', musicbrainz_releasegroupid: 'MusicBrainz release group ID',
  musicbrainz_djmixerid: 'MusicBrainz DJ mixer ID', albumartistsort: 'Album artist sort', albumartistssort: 'Album artists sort',
}
export function fieldLabel(field: string): string {
  const main = mainFields.find((f) => f.field === field)?.label ?? irregularFields[field]
  if (main) return main
  if (field.startsWith('musicbrainz_') && field.endsWith('id')) return `MusicBrainz ${field.slice(12, -2)} ID`
  if (field.startsWith('replaygain_')) return `ReplayGain ${field.slice(11).replace(/_/g, ' ')}`
  if (field.startsWith('r128_')) return `R128 ${field.slice(5).replace(/_/g, ' ')}`
  if (field.endsWith('sort')) return `${cap(field.slice(0, -4))} sort`
  if (field.endsWith('total')) return `${cap(field.slice(0, -5))} total`
  return cap(field.replace(/_/g, ' '))
}
