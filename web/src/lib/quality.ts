import type { Quality, Track } from '../api/types'

export interface Tape { text: string; cls: '' | 'hi' | 'master' | 'atmos' | 'lossy' }

const tapeClass = (b: string): Tape['cls'] =>
  /^Hi-Res 24\/(176\.4|192)$/.test(b) ? 'master' : b.startsWith('Hi-Res') ? 'hi' : b.startsWith('MP3') || b === 'AAC' ? 'lossy' : ''

export function tapes(q?: Quality): Tape[] {
  if (!q) return []
  return [
    ...(q.badge ? [{ text: q.badge, cls: tapeClass(q.badge) }] : []),
    ...(q.atmos ? [{ text: 'Dolby Atmos', cls: 'atmos' as const }] : []),
  ]
}

export function libraryTape(quality: string): Tape {
  const m = /(\d+)\/([\d.]+)$/.exec(quality)
  if (!m) return { text: quality, cls: quality ? 'lossy' : '' }
  const [, bits, rate] = m
  if (Number(bits) > 16 || Number(rate) > 48) { const text = `Hi-Res ${bits}/${rate}`; return { text, cls: tapeClass(text) } }
  return { text: bits === '16' && rate === '44.1' ? 'CD 16/44.1' : 'Lossless', cls: '' }
}

export function words(q?: Quality): string {
  if (!q) return ''
  const codec = (q.codec ?? '').toUpperCase()
  return q.bit_depth && q.sample_rate ? `${codec} ${q.bit_depth}-bit ${q.sample_rate / 1000} kHz` : (q.badge ?? codec)
}

export const short = (codec: string, bitDepth: number, sampleRate: number) =>
  bitDepth && sampleRate ? `${codec.toUpperCase()} ${bitDepth}/${sampleRate / 1000}` : codec.toUpperCase()

export function sameQuality(tracks: Track[]): string {
  const first = tracks[0]?.quality?.badge
  return !first || tracks.some((t) => t.quality?.badge !== first) ? '' : `All ${first}`
}
