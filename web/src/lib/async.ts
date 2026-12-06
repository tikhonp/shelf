import { nextTick, onBeforeUnmount, onMounted, onScopeDispose, ref, watch, type Directive, type Ref } from 'vue'
import { ApiError, errorText } from '../api/client'
import type { Item, ItemStatus, SaveRefusal, Source, Wrapper } from '../api/types'
import { count, isIncompleteOnly } from './format'

export const load = (key: string): string | null => { try { return localStorage.getItem(key) } catch { return null } }
export const save = (key: string, value: string) => { try { localStorage.setItem(key, value) } catch {} }

export function coalesce<A extends unknown[]>(fn: (...args: A) => Promise<void>) {
  let active: Promise<void> | null = null, queued: A | null = null
  return (...args: A): Promise<void> => {
    if (active) { queued = args; return active }
    const run = async (first: A) => {
      let next: A | null = first
      while (next) { const cur = next; next = null; await fn(...cur); if (queued) { next = queued; queued = null } }
    }
    return (active = run(args).finally(() => { active = null }))
  }
}

export const sameList = (a: string[], b: string[]) => a.length === b.length && a.every((v, i) => v === b[i])
export const toggleIn = <T>(list: T[], item: T) => (list.includes(item) ? list.filter((x) => x !== item) : [...list, item])
export const baseName = (path: string) => path.split('/').pop() || path
export const mergeById = <T extends { id: number }>(prev: T[], next: T[]) => {
  const seen = new Set(prev.map((x) => x.id))
  return [...prev, ...next.filter((x) => !seen.has(x.id))]
}
export function persisted<T>(key: string, fallback: T, parse: (raw: string) => T, serialize: (v: T) => string): Ref<T> {
  const raw = load(key), state = ref(raw !== null ? parse(raw) : fallback) as Ref<T>
  watch(state, (v) => save(key, serialize(v)), { flush: 'sync' })
  return state
}
export const readNum = (key: string, fallback: number) => { const raw = load(key), n = raw === null || raw === '' ? NaN : Number(raw); return Number.isFinite(n) ? n : fallback }
export const keepNum = (key: string, value: number) => save(key, String(value))
export const refusalOf = (err: unknown): SaveRefusal | undefined => (err instanceof ApiError ? (err.body as SaveRefusal | undefined) : undefined)
export async function runBusy<T>(busy: Ref<boolean>, error: Ref<string>, fn: () => Promise<T>): Promise<T | undefined> {
  busy.value = true; error.value = ''
  try { return await fn() } catch (err) { error.value = errorText(err); return undefined } finally { busy.value = false }
}
export function usePopup(open: Ref<boolean>, isInside: (t: Node | null) => boolean, onClose: (byEsc: boolean) => void, onOpen?: () => void) {
  const outside = (e: Event) => { if (!isInside(e.target as Node | null)) onClose(false) }
  const onEsc = (e: KeyboardEvent) => { if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); onClose(true) } }
  const set = (on: boolean) => {
    if (on) { document.addEventListener('pointerdown', outside); document.addEventListener('keydown', onEsc, true) }
    else { document.removeEventListener('pointerdown', outside); document.removeEventListener('keydown', onEsc, true) }
  }
  watch(open, (on) => { set(on); if (on && onOpen) void nextTick(onOpen) }, { immediate: true })
  onBeforeUnmount(() => set(false))
}

const focusableSelector = 'button:not(:disabled), [href], input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex="-1"])'
export function useFocusTrap(el: Ref<HTMLElement | undefined>, onClose: () => void, options?: { fallback?: Ref<HTMLElement | undefined>; initialSelector?: string }) {
  let active = false, opener: HTMLElement | null = null
  const suspended = (node: HTMLElement) => !!node.closest('[inert]') || (() => { const d = document.querySelector<HTMLElement>('dialog[open]'); return !!d && !d.contains(node) })()
  const onKey = (e: KeyboardEvent) => {
    const node = el.value; if (!node || suspended(node)) return
    if ([...document.querySelectorAll<HTMLElement>('[aria-modal="true"]')].filter((m) => !m.closest('[inert]')).at(-1) !== node) return
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); e.stopImmediatePropagation(); onClose(); return }
    if (e.key !== 'Tab') return
    const nodes = [...node.querySelectorAll<HTMLElement>(focusableSelector)]
    if (!nodes.length) { e.preventDefault(); e.stopImmediatePropagation(); options?.fallback?.value?.focus(); return }
    const first = nodes[0]!, last = nodes[nodes.length - 1]!, cur = document.activeElement
    if (e.shiftKey ? (cur === first || !node.contains(cur)) : (cur === last || !node.contains(cur))) { e.preventDefault(); e.stopImmediatePropagation(); (e.shiftKey ? last : first).focus() }
  }
  const attach = (node: HTMLElement) => {
    if (active) return; active = true
    opener = document.activeElement instanceof HTMLElement ? document.activeElement : null
    document.addEventListener('keydown', onKey, true)
    if (!suspended(node) && !node.contains(document.activeElement)) ((options?.initialSelector ? node.querySelector<HTMLElement>(options.initialSelector) : null) ?? node.querySelector<HTMLElement>(focusableSelector) ?? options?.fallback?.value)?.focus()
  }
  const detach = (prevNode?: HTMLElement | null) => {
    if (!active) return; active = false; document.removeEventListener('keydown', onKey, true)
    const target = opener; opener = null
    if (!document.querySelector('dialog[open]') && target?.isConnected && (!document.activeElement || document.activeElement === document.body || prevNode?.contains(document.activeElement))) target.focus()
  }
  onMounted(() => { if (el.value) attach(el.value) })
  watch(el, (node, prev) => { if (prev && prev !== node) detach(prev); if (node) attach(node) }, { flush: 'post' })
  onBeforeUnmount(() => detach(el.value))
}

function sharedClock(ms: number) {
  const now = ref(Date.now()); let refs = 0, timer: ReturnType<typeof setInterval> | undefined
  return (): Ref<number> => {
    if (refs++ === 0) { now.value = Date.now(); timer = setInterval(() => (now.value = Date.now()), ms) }
    onScopeDispose(() => { if (--refs === 0) { clearInterval(timer); timer = undefined } })
    return now
  }
}
export const useNow = sharedClock(1000)
export const useMinute = sharedClock(30_000)

const applyVars = (el: HTMLElement, b: { value: Record<string, string> }) => { for (const [k, v] of Object.entries(b.value)) el.style.setProperty(k, v) }
export const vVars: Directive<HTMLElement, Record<string, string>> = { mounted: applyVars, updated: applyVars }

export const isTyping = (e: KeyboardEvent) => { const el = e.target as HTMLElement | null; return !!el && (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable) }
export const moved = (key: string, cursor: number, rows: number) => !rows ? null : key === 'ArrowDown' ? Math.min(rows - 1, cursor + 1) : key === 'ArrowUp' ? Math.max(0, cursor - 1) : null

export async function copyText(text: string, fallback?: HTMLElement | null): Promise<boolean> {
  try { await navigator.clipboard.writeText(text); return true }
  catch {
    if (fallback) { const r = document.createRange(); r.selectNodeContents(fallback); const s = window.getSelection(); s?.removeAllRanges(); s?.addRange(r) }
    return false
  }
}

type MediaEntry = { matches: Ref<boolean>; list: MediaQueryList; on: (e: MediaQueryListEvent) => void; refs: number }
const mediaCache = new WeakMap<typeof window.matchMedia, Map<string, MediaEntry>>()
function useMedia(query: string): Ref<boolean> {
  const mm = window.matchMedia; if (!mm) return ref(false)
  let byQuery = mediaCache.get(mm); if (!byQuery) { byQuery = new Map(); mediaCache.set(mm, byQuery) }
  let entry = byQuery.get(query)
  if (!entry) {
    const list = mm(query), matches = ref(list?.matches ?? false), on = (e: MediaQueryListEvent) => (matches.value = e.matches)
    list?.addEventListener('change', on); entry = { matches, list, on, refs: 0 }; byQuery.set(query, entry)
  }
  entry.refs++; const cur = entry, map = byQuery
  onScopeDispose(() => { if (--cur.refs === 0) { cur.list?.removeEventListener('change', cur.on); map.delete(query) } })
  return entry.matches
}
export const usePhone = () => useMedia('(max-width: 719px)')
export const useStacked = () => useMedia('(max-width: 1100px)')
export function useKeyboard(): Ref<number> {
  const covered = ref(0), vv = window.visualViewport
  if (!vv) return covered
  const update = () => { const h = window.innerHeight - vv.height - vv.offsetTop; covered.value = h > 120 ? Math.round(h) : 0 }
  update(); vv.addEventListener('resize', update); vv.addEventListener('scroll', update)
  onScopeDispose(() => { vv.removeEventListener('resize', update); vv.removeEventListener('scroll', update) })
  return covered
}

export const rowLine = (it: Item, wide = false) =>
  it.ref.kind === 'track' ? [it.artist, it.album].filter(Boolean).join(' · ')
    : it.ref.kind === 'playlist' ? [it.artist, it.track_count ? count(it.track_count, 'track') : ''].filter(Boolean).join(' · ')
    : it.ref.kind === 'artist' ? (it.track_count ? count(it.track_count, 'release') : '')
    : [it.artist, it.year ? String(it.year) : '', wide ? it.label : ''].filter(Boolean).join(' · ')
export const itemKey = (it: Item) => `${it.ref.source}:${it.ref.kind}:${it.ref.id}`
export const downloadable = (it: Item) => it.ref.kind !== 'artist' && it.ref.kind !== 'label'

export type Lamp = 'ok' | 'warn' | 'bad' | 'off'
export interface StateText { led: string; text: string }
const waitStates = new Set(['signed_out', 'awaiting_code', 'signing_in', 'starting'])
export const sourceLamp = (s: Source, switchedOff = false): Lamp =>
  !s.enabled || switchedOff ? 'off' : s.health.ok ? 'ok' : waitStates.has((s.health.detail as Partial<Wrapper> | undefined)?.state ?? '') ? 'warn' : 'bad'
export const sourceState = (s: Source, switchedOff: boolean) => !s.enabled ? 'Not set up' : switchedOff ? 'Off' : s.health.ok ? 'On' : s.health.message || "Doesn't work"
export const percent = (st?: Pick<ItemStatus, 'tracks_done' | 'tracks_total'>) => st?.tracks_total ? Math.min(100, Math.round(((st.tracks_done ?? 0) / st.tracks_total) * 100)) : 0
export function stateText(st?: ItemStatus): StateText | null {
  if (!st) return null
  if (st.state === 'in_library') return { led: 'ok', text: 'In library' }
  if (st.state === 'queued') return { led: '', text: 'Queued' }
  if (st.state === 'running') return { led: 'run blink', text: `Downloading ${percent(st)}%` }
  if (st.state === 'partial') return { led: 'warn', text: isIncompleteOnly({ status: 'partial', tracks_failed: st.tracks_failed ?? 0, tracks_unavailable: st.tracks_unavailable ?? 0, error: st.error }) ? 'Incomplete' : 'Done with errors' }
  return st.state === 'failed' ? { led: 'bad', text: 'Failed' } : null
}
