import type { Format, Kind, Quality } from '../api/types'

export const menuFormats = (formats: Format[]) => [...formats.filter((f) => f.default), ...formats.filter((f) => !f.default)]
export const defaultFormat = (formats: Format[]) => menuFormats(formats)[0]
const below = (f: Format, o: Format) => (f.bit_depth! !== o.bit_depth! ? f.bit_depth! < o.bit_depth! : f.sample_rate! < o.sample_rate!)

export function releaseFormats(formats: Format[], kind: Kind, quality: Quality | undefined): Format[] {
  const bits = quality?.bit_depth, rate = quality?.sample_rate
  if ((kind !== 'album' && kind !== 'track') || !bits || !rate) return formats
  const covering = formats.filter((f) => f.bit_depth && f.sample_rate && f.bit_depth >= bits && f.sample_rate >= rate)
  const least = covering.reduce<Format | undefined>((a, f) => (!a || below(f, a) ? f : a), undefined)
  if (!least) return formats
  const kept = formats.filter((f) => f === least || !covering.includes(f))
  return kept.some((f) => f.default) ? kept : kept.map((f) => (f === least ? { ...f, default: true } : f))
}

export const knobAngles = (n: number) => (n < 2 ? [45] : Array.from({ length: n }, (_, i) => 45 + (90 * i) / (n - 1)))
export const typeAngles = [-75, -40, 40, 75]

export function topFrequency(format: Format | undefined, sampleRate: number | undefined): number | undefined {
  const limit = format?.description.match(/([\d.]+) kHz/)?.[1]
  const rates = [sampleRate, limit ? Number(limit) * 1000 : undefined].filter((r): r is number => !!r)
  return rates.length ? Math.min(...rates) / 2 : undefined
}
