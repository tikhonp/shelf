import { onBeforeUnmount, onMounted } from 'vue'
import { isTyping, usePhone } from './async'

export interface KeySpec {
  key: string
  mod?: boolean
  shift?: boolean
  inInput?: boolean
  inButton?: boolean
  run: (e: KeyboardEvent) => boolean | void
}

export interface KeyRow {
  what: string
  combos: string[][]
}

export interface KeyGroup {
  name: string
  keys: KeyRow[]
}

export type KeyPage = 'library' | 'inbox' | 'search' | 'downloads' | 'memory' | 'status'

export const hasOpenModal = () => !!document.querySelector('[aria-modal="true"], dialog[open]')

export function blurActiveInput(): boolean {
  const el = document.activeElement
  if (!(el instanceof HTMLElement)) return false
  if (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.tagName === 'SELECT' || el.isContentEditable) {
    el.blur()
    return true
  }
  return false
}

export function blurInside(container: HTMLElement | null | undefined) {
  const el = document.activeElement
  if (container && el instanceof HTMLElement && container.contains(el)) el.blur()
}

export function matchKey(e: KeyboardEvent, spec: Pick<KeySpec, 'key' | 'mod' | 'shift' | 'inInput' | 'inButton'>): boolean {
  if (e.isComposing || e.keyCode === 229) return false
  const hasMod = e.ctrlKey || e.metaKey
  if (spec.mod) {
    if (!hasMod || e.altKey || !!spec.shift !== e.shiftKey) return false
  } else {
    if (hasMod || e.altKey) return false
    if (!spec.inInput && isTyping(e)) return false
    if (!spec.inButton && (e.key === 'Enter' || e.key === ' ')) {
      const tag = (e.target as HTMLElement | null)?.tagName
      if (tag === 'BUTTON' || (e.key === 'Enter' && tag === 'A')) return false
    }
  }
  return spec.key.length === 1 ? e.key.toLowerCase() === spec.key.toLowerCase() : e.key === spec.key
}

export function useKeys(bindings: KeySpec[] | (() => KeySpec[]), options?: { enabled?: () => boolean; allowPhone?: boolean }) {
  const phone = usePhone()
  const onKey = (e: KeyboardEvent) => {
    if (e.defaultPrevented || (!options?.allowPhone && phone.value) || hasOpenModal()) return
    if (options?.enabled && !options.enabled()) return
    const list = typeof bindings === 'function' ? bindings() : bindings
    for (const spec of list) {
      if (!matchKey(e, spec)) continue
      if (spec.run(e) !== false) {
        e.preventDefault()
        return
      }
    }
  }
  onMounted(() => document.addEventListener('keydown', onKey))
  onBeforeUnmount(() => document.removeEventListener('keydown', onKey))
}

export interface ListStep<T> {
  index: number
  item: T
  open: boolean
}

export function stepList<T>(
  items: readonly T[],
  delta: -1 | 1,
  state: { openIndex: number; cursor: number; lastOpenIndex?: number; switchOpen: boolean },
): ListStep<T> | null {
  if (!items.length) return null
  const clamp = (i: number) => Math.max(0, Math.min(items.length - 1, i))
  if (state.switchOpen) {
    if (state.openIndex >= 0) {
      const next = clamp(state.openIndex + delta)
      return { index: next, item: items[next]!, open: next !== state.openIndex }
    }
    const base = state.lastOpenIndex ?? 0
    const next = clamp(delta > 0 ? base : base - 1)
    return { index: next, item: items[next]!, open: true }
  }
  const next = state.cursor < 0 ? (delta > 0 ? 0 : items.length - 1) : clamp(state.cursor + delta)
  return { index: next, item: items[next]!, open: false }
}

const g = (name: string, ...rows: [string, ...(string | string[])[]][]): KeyGroup => ({
  name,
  keys: rows.map(([what, ...parts]) => ({
    what,
    combos: parts.every((p) => typeof p === 'string') ? [parts as string[]] : (parts as string[][]),
  })),
})

const helpGroup = g('Help', ['Tagging guide', 'G'], ['This sheet', '?'])

export const keyGroupsByPage: Record<KeyPage, KeyGroup[]> = {
  library: [
    g(
      'List',
      ['Move cursor or switch album', ['↑', '↓'], ['K', 'J']],
      ['Open the album', 'Enter'],
      ['Select the row', 'X'],
      ['Search the list', '/'],
      ['Open the filter', 'F'],
      ['Close or unselect', 'Esc'],
    ),
    g('Views', ['History', 'H'], ['Bulk run', 'B'], ['Tagging guide', 'G'], ['This sheet', '?']),
    g(
      'Fields',
      ['Next field', 'Tab'],
      ['Previous field', 'Shift', 'Tab'],
      ['Edit the field', 'Enter'],
      ['Leave the field', 'Esc'],
      ['Revert the field', 'R'],
      ['Add a value', '+'],
      ['Note on the field', 'N'],
      ['All fields', 'A'],
      ['Open the cover', 'C'],
    ),
    g('Suggestions', ['Accept the first, second or third', '1', '2', '3']),
    g('Tracks', ['Previous or next track', '[', ']'], ['All tracks', '0'], ['Play or pause', 'Space'], ['Back or forward 10 seconds', '←', '→']),
    g('Saving', ['Save', 'Ctrl', 'S'], ['Discard', 'Ctrl', 'Shift', 'D'], ['Fix the first open issue', 'I']),
  ],
  inbox: [
    g(
      'List',
      ['Move cursor or switch proposal', ['↑', '↓'], ['K', 'J']],
      ['Open the proposal', 'Enter'],
      ['Search the inbox', '/'],
      ['Close or unselect', 'Esc'],
    ),
    g(
      'Review',
      ['Accept selected fields', ['A'], ['Ctrl', 'Enter']],
      ['Decline the rest or all', 'D'],
      ['Switch all fields on or off', 'S'],
      ['Expand or collapse groups', 'E'],
      ['Save edited values', 'Ctrl', 'S'],
      ['Discard edited values', 'Ctrl', 'Shift', 'D'],
    ),
    g(
      'Views',
      ['Fields, Brief, Files or Talkback', '1', '2', '3', '4'],
      ['Reply in Talkback', 'R'],
      ['Send Talkback reply', 'Ctrl', 'Enter'],
      ['Open album in Library', 'O'],
      ['Memory', 'M'],
      ['Tagging guide', 'G'],
      ['This sheet', '?'],
    ),
  ],
  search: [
    g('List', ['Move cursor or switch result', ['↑', '↓'], ['K', 'J']], ['Open the item', 'Enter'], ['Search', '/'], ['Close or unselect', 'Esc']),
    helpGroup,
  ],
  downloads: [
    g('List', ['Move cursor or switch download', ['↑', '↓'], ['K', 'J']], ['Open the download', 'Enter'], ['Close or unselect', 'Esc']),
    helpGroup,
  ],
  memory: [
    g('Memory', ['Rules, Preferences or Context', '1', '2', '3'], ['New rule', 'N'], ['Close form or back to Inbox', 'Esc']),
    helpGroup,
  ],
  status: [
    g('Status', ['Check again', 'R'], ['Close dialog', 'Esc']),
    helpGroup,
  ],
}

export function keyPageForRoute(name: unknown): KeyPage {
  if (name === 'inbox' || name === 'proposal') return 'inbox'
  if (name === 'memory') return 'memory'
  if (name === 'search') return 'search'
  if (name === 'downloads' || name === 'download') return 'downloads'
  if (name === 'status') return 'status'
  return 'library'
}

export function keyColumns(page: KeyPage): KeyGroup[][] {
  const groups = keyGroupsByPage[page]
  if (page === 'library') return [groups.slice(0, 2), groups.slice(2, 3), groups.slice(3)]
  return groups.map((item) => [item])
}
