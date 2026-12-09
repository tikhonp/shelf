import type { LibraryCount } from '../api/types'

export type GenreStatus = 'exact' | 'case' | 'typo' | 'new'
export interface GenreCheck { status: GenreStatus; similar: LibraryCount[] }
export interface GenrePart { text: string; start: number; end: number }
export interface GenreIssue { part: GenrePart; status: Exclude<GenreStatus, 'exact'>; similar: LibraryCount[] }
export interface GenreValueCheck { multi: boolean; issues: GenreIssue[] }

export const DEFAULT_GENRE_SEPARATORS = [';', '/', ',']

function separatorRx(separators: readonly string[]): RegExp | null {
  const clean = separators.filter((s) => s.length > 0)
  if (!clean.length) return null
  const ordered = [...new Set(clean)].sort((a, b) => b.length - a.length)
  return new RegExp(ordered.map((s) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|'), 'gi')
}

interface RawPart { start: number; end: number; part: GenrePart }

function rawGenreParts(input: string, separators: readonly string[]): RawPart[] {
  const rx = separatorRx(separators)
  const spans: [number, number][] = []
  if (!rx) {
    spans.push([0, input.length])
  } else {
    let pos = 0
    for (const m of input.matchAll(rx)) {
      const at = m.index ?? 0
      spans.push([pos, at])
      pos = at + m[0].length
    }
    spans.push([pos, input.length])
  }
  return spans.map(([start, end]) => {
    const raw = input.slice(start, end)
    const lead = raw.length - raw.trimStart().length
    const text = raw.trim()
    return {
      start,
      end,
      part: text
        ? { text, start: start + lead, end: start + lead + text.length }
        : { text: '', start: start + lead, end },
    }
  })
}

export function splitGenreParts(input: string, separators: readonly string[] = DEFAULT_GENRE_SEPARATORS): GenrePart[] {
  return rawGenreParts(input, separators)
    .map((r) => r.part)
    .filter((p) => p.text.length > 0)
}

export function partAtCaret(
  input: string,
  caret: number,
  separators: readonly string[] = DEFAULT_GENRE_SEPARATORS,
): { part: GenrePart; others: string[] } {
  const raw = rawGenreParts(input, separators)
  const at = Math.max(0, Math.min(input.length, caret))
  let idx = raw.findIndex((r) => at >= r.start && at <= r.end)
  if (idx < 0) {
    for (let i = raw.length - 1; i >= 0; i--) {
      if (at >= raw[i]!.start) { idx = i; break }
    }
    if (idx < 0) idx = 0
  }
  const current = raw[idx]!
  const others = raw.filter((_, i) => i !== idx).map((r) => r.part.text).filter(Boolean)
  return { part: current.part, others }
}

export function checkGenreValue(
  input: string,
  library: LibraryCount[],
  separators: readonly string[] = DEFAULT_GENRE_SEPARATORS,
): GenreValueCheck {
  const parts = splitGenreParts(input, separators)
  if (!parts.length) return { multi: false, issues: [] }
  const issues: GenreIssue[] = []
  for (const part of parts) {
    const res = checkGenre(part.text, library)
    if (res && res.status !== 'exact') {
      issues.push({ part, status: res.status, similar: res.similar })
    }
  }
  return { multi: parts.length > 1, issues }
}

const foldGenre = (s: string) =>
  s
    .normalize('NFKD')
    .replace(/[\u0300-\u036f]/g, '')
    .toLowerCase()
    .replace(/[‐–—−―]/g, '-')
    .replace(/[‘’‛′]/g, "'")
    .trim()

export function canonicalWords(s: string): string[] {
  const norm = foldGenre(s)
    .replace(/\brnb\b/g, 'r and b')
    .replace(/'n'/g, ' and ')
    .replace(/[&+]/g, ' and ')
    .replace(/(^|\s)n(?=\s|$)/g, '$1and')
    .replace(/[^\p{L}\p{N}]+/gu, ' ')
    .trim()
  return norm ? norm.split(/\s+/) : []
}

const compactOf = (words: string[]) => words.join('')

function damerau(a: string[], b: string[]): number {
  const m = a.length, n = b.length
  if (Math.abs(m - n) > 2) return 3
  const d: number[][] = Array.from({ length: m + 1 }, () => new Array<number>(n + 1).fill(0))
  for (let i = 0; i <= m; i++) d[i]![0] = i
  for (let j = 0; j <= n; j++) d[0]![j] = j
  for (let i = 1; i <= m; i++) {
    for (let j = 1; j <= n; j++) {
      const cost = a[i - 1] === b[j - 1] ? 0 : 1
      let v = Math.min(d[i - 1]![j]! + 1, d[i]![j - 1]! + 1, d[i - 1]![j - 1]! + cost)
      if (i > 1 && j > 1 && a[i - 1] === b[j - 2] && a[i - 2] === b[j - 1]) {
        v = Math.min(v, d[i - 2]![j - 2]! + cost)
      }
      d[i]![j] = v
    }
  }
  return d[m]![n]!
}

function isAdjacentSwap(a: string[], b: string[]): boolean {
  if (a.length !== b.length) return false
  let diff = -1
  for (let i = 0; i < a.length; i++) {
    if (a[i] === b[i]) continue
    if (diff !== -1) return false
    if (i + 1 >= a.length || a[i] !== b[i + 1] || a[i + 1] !== b[i]) return false
    diff = i
    i++
  }
  return diff !== -1
}

function sameSorted(a: string[], b: string[]): boolean {
  if (a.length !== b.length) return false
  const sa = [...a].sort(), sb = [...b].sort()
  return sa.every((w, i) => w === sb[i])
}

function typoScore(aWords: string[], aComp: string, aPts: string[], bWords: string[], bComp: string): number | null {
  if (!aComp || !bComp) return null
  if (aComp.length >= 2 && aComp === bComp) return 0
  if (aWords.length >= 2 && aWords.length === bWords.length && sameSorted(aWords, bWords)) return 1
  const bPts = [...bComp]
  const maxLen = Math.max(aPts.length, bPts.length), minLen = Math.min(aPts.length, bPts.length)
  if (maxLen < 4 || minLen < 3) return null
  const dist = damerau(aPts, bPts)
  if (dist === 1) {
    if (maxLen >= 5 || aPts.length !== bPts.length || aPts[0] === bPts[0] || isAdjacentSwap(aPts, bPts)) return 2
    return null
  }
  if (dist === 2 && maxLen >= 7 && minLen >= 6) return 3
  return null
}

const byPopularity = (a: LibraryCount, b: LibraryCount) =>
  b.albums - a.albums || a.name.toLowerCase().localeCompare(b.name.toLowerCase()) || a.name.localeCompare(b.name)

export function checkGenre(input: string, library: LibraryCount[]): GenreCheck | null {
  const trimmed = input.trim()
  if (!trimmed) return null
  if (library.some((g) => g.name === trimmed)) return { status: 'exact', similar: [] }

  const lower = trimmed.toLowerCase()
  const caseMatches = library.filter((g) => g.name.toLowerCase() === lower).sort(byPopularity)
  if (caseMatches.length) return { status: 'case', similar: caseMatches.slice(0, 3) }

  const aWords = canonicalWords(trimmed), aComp = compactOf(aWords), aPts = [...aComp]
  const scored: { genre: LibraryCount; score: number }[] = []
  for (const g of library) {
    const bWords = canonicalWords(g.name), bComp = compactOf(bWords)
    const score = typoScore(aWords, aComp, aPts, bWords, bComp)
    if (score !== null) scored.push({ genre: g, score })
  }
  if (scored.length) {
    scored.sort((x, y) => x.score - y.score || byPopularity(x.genre, y.genre))
    return { status: 'typo', similar: scored.slice(0, 3).map((x) => x.genre) }
  }
  return { status: 'new', similar: [] }
}

export function suggestGenres(input: string, library: LibraryCount[], exclude: string[] = [], limit = 30): LibraryCount[] {
  const trimmed = input.trim()
  const excluded = new Set(exclude.map((x) => x.trim().toLowerCase()).filter(Boolean))
  if (!trimmed) {
    return [...library]
      .filter((g) => !excluded.has(g.name.toLowerCase()))
      .sort(byPopularity)
      .slice(0, limit)
  }

  const qLower = foldGenre(trimmed)
  const aWords = canonicalWords(trimmed), aComp = compactOf(aWords), aPts = [...aComp]
  const matches: { genre: LibraryCount; rank: number; sub: number; ex: number }[] = []

  for (const g of library) {
    const gLower = foldGenre(g.name)
    const bWords = canonicalWords(g.name), bComp = compactOf(bWords)
    let rank = -1, sub = 0
    if (gLower.startsWith(qLower) || (aComp.length > 0 && bComp.startsWith(aComp))) {
      rank = 0
      sub = g.name === trimmed ? 0 : gLower === qLower || bComp === aComp ? 1 : 2
    } else if (aWords.length > 0 && aWords.every((aw) => bWords.some((bw) => bw.startsWith(aw)))) {
      rank = 1
    } else if (gLower.includes(qLower) || (aComp.length >= 2 && bComp.includes(aComp))) {
      rank = 2
    } else {
      const ts = typoScore(aWords, aComp, aPts, bWords, bComp)
      if (ts !== null) { rank = 3; sub = ts }
    }
    if (rank !== -1) {
      matches.push({ genre: g, rank, sub, ex: excluded.has(g.name.toLowerCase()) ? 1 : 0 })
    }
  }
  matches.sort((x, y) => x.rank - y.rank || x.sub - y.sub || x.ex - y.ex || byPopularity(x.genre, y.genre))
  return matches.slice(0, limit).map((x) => x.genre)
}
