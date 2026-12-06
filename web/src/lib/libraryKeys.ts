import { isTyping } from './async'

export type LibraryAction =
  | 'search' | 'filter' | 'history' | 'guide' | 'keys' | 'all-fields' | 'cover' | 'revert' | 'add-value' | 'note'
  | 'suggest-1' | 'suggest-2' | 'suggest-3' | 'track-prev' | 'track-next' | 'track-all' | 'play' | 'back' | 'forward'
  | 'save' | 'discard' | 'fix' | 'leave' | 'edit' | 'row-up' | 'row-down' | 'open' | 'select-row' | 'bulk'

const plain: Record<string, LibraryAction> = {
  '/': 'search', f: 'filter', h: 'history', g: 'guide', '?': 'keys', a: 'all-fields', c: 'cover', r: 'revert', '+': 'add-value', n: 'note',
  '1': 'suggest-1', '2': 'suggest-2', '3': 'suggest-3', '[': 'track-prev', ']': 'track-next', '0': 'track-all', ' ': 'play',
  ArrowLeft: 'back', ArrowRight: 'forward', ArrowUp: 'row-up', ArrowDown: 'row-down', i: 'fix', Enter: 'edit', x: 'select-row', b: 'bulk',
}

export function libraryAction(e: KeyboardEvent): LibraryAction | null {
  const mod = e.ctrlKey || e.metaKey
  if (mod && e.shiftKey && e.key.toLowerCase() === 'd') return 'discard'
  if (mod && e.key.toLowerCase() === 's') return 'save'
  if (e.key === 'Escape') return 'leave'
  if (mod || e.altKey || isTyping(e)) return null
  if ((e.key === 'Enter' || e.key === ' ') && (e.target as HTMLElement | null)?.tagName === 'BUTTON') return null
  return plain[e.key.length === 1 ? e.key.toLowerCase() : e.key] ?? null
}

const g = (name: string, ...rows: [string, ...string[]][]) => ({ name, keys: rows.map(([what, ...keys]) => ({ what, keys })) })
export const keyGroups = [
  g('List', ['Move the row cursor', '↑', '↓'], ['Open the album', 'Enter'], ['Select the row', 'X'], ['Search the list', '/'], ['Open the filter', 'F']),
  g('Views', ['History', 'H'], ['Bulk run', 'B'], ['Tagging guide', 'G'], ['This sheet', '?']),
  g('Fields', ['Next field', 'Tab'], ['Previous field', 'Shift', 'Tab'], ['Edit the field', 'Enter'], ['Leave the field', 'Esc'], ['Revert the field', 'R'], ['Add a value', '+'], ['Note on the field', 'N'], ['All fields', 'A'], ['Open the cover', 'C']),
  g('Suggestions', ['Accept the first, second or third', '1', '2', '3']),
  g('Tracks', ['Previous or next track', '[', ']'], ['All tracks', '0'], ['Play or pause', 'Space'], ['Back or forward 10 seconds', '←', '→']),
  g('Saving', ['Save', 'Ctrl', 'S'], ['Discard', 'Ctrl', 'Shift', 'D'], ['Fix the first open issue', 'I']),
]
