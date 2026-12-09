import { expect, test } from 'vitest'
import { keyColumns, keyPageForRoute, matchKey, stepList } from './keys'

function press(key: string, tag = 'BODY', over: KeyboardEventInit = {}) {
  const e = new KeyboardEvent('keydown', { key, ...over })
  Object.defineProperty(e, 'target', { value: document.createElement(tag) })
  return e
}

test('plain keys act outside a field and match single characters case-insensitively', () => {
  expect(matchKey(press('h'), { key: 'h' })).toBe(true)
  expect(matchKey(press('H'), { key: 'h' })).toBe(true)
  expect(matchKey(press('?'), { key: '?' })).toBe(true)
  expect(matchKey(press('2'), { key: '2' })).toBe(true)
  expect(matchKey(press(' '), { key: ' ' })).toBe(true)
  expect(matchKey(press('z'), { key: 'a' })).toBe(false)
})

test('typing in an input, textarea, or select blocks plain keys while keeping mod and inInput shortcuts', () => {
  for (const tag of ['INPUT', 'TEXTAREA', 'SELECT']) {
    expect(matchKey(press('h', tag), { key: 'h' })).toBe(false)
    expect(matchKey(press('ArrowDown', tag), { key: 'ArrowDown' })).toBe(false)
    expect(matchKey(press('Escape', tag), { key: 'Escape', inInput: true })).toBe(true)
    expect(matchKey(press('s', tag, { ctrlKey: true }), { key: 's', mod: true })).toBe(true)
    expect(matchKey(press('s', tag, { metaKey: true }), { key: 's', mod: true })).toBe(true)
    expect(matchKey(press('d', tag, { ctrlKey: true, shiftKey: true }), { key: 'd', mod: true, shift: true })).toBe(true)
    expect(matchKey(press('Enter', tag, { ctrlKey: true }), { key: 'Enter', mod: true })).toBe(true)
  }
})

test('browser shortcuts and focused buttons or links keep their keys', () => {
  expect(matchKey(press('r', 'BODY', { metaKey: true }), { key: 'r' })).toBe(false)
  expect(matchKey(press('r', 'BODY', { altKey: true }), { key: 'r' })).toBe(false)
  expect(matchKey(press('Enter', 'BUTTON'), { key: 'Enter' })).toBe(false)
  expect(matchKey(press(' ', 'BUTTON'), { key: ' ' })).toBe(false)
  expect(matchKey(press('Enter', 'A'), { key: 'Enter' })).toBe(false)
  expect(matchKey(press('a', 'BUTTON'), { key: 'a' })).toBe(true)
})

test('stepList moves cursor when closed and switches open item when open', () => {
  const items = [10, 20, 30]
  // Closed list: ArrowDown starts at 0, ArrowUp starts at end, clamped at bounds.
  expect(stepList(items, 1, { openIndex: -1, cursor: -1, switchOpen: false })).toEqual({ index: 0, item: 10, open: false })
  expect(stepList(items, -1, { openIndex: -1, cursor: -1, switchOpen: false })).toEqual({ index: 2, item: 30, open: false })
  expect(stepList(items, 1, { openIndex: -1, cursor: 1, switchOpen: false })).toEqual({ index: 2, item: 30, open: false })
  expect(stepList(items, 1, { openIndex: -1, cursor: 2, switchOpen: false })).toEqual({ index: 2, item: 30, open: false })

  // Open list: switches directly to next/previous item.
  expect(stepList(items, 1, { openIndex: 0, cursor: 0, switchOpen: true })).toEqual({ index: 1, item: 20, open: true })
  expect(stepList(items, -1, { openIndex: 0, cursor: 0, switchOpen: true })).toEqual({ index: 0, item: 10, open: false })

  // Previously open item vanished from list (e.g. accepted proposal left Pending): jumps to adjacent item.
  expect(stepList([10, 30], 1, { openIndex: -1, cursor: -1, lastOpenIndex: 1, switchOpen: true })).toEqual({ index: 1, item: 30, open: true })
  expect(stepList([10, 30], -1, { openIndex: -1, cursor: -1, lastOpenIndex: 1, switchOpen: true })).toEqual({ index: 0, item: 10, open: true })
  expect(stepList([10], 1, { openIndex: -1, cursor: -1, lastOpenIndex: 1, switchOpen: true })).toEqual({ index: 0, item: 10, open: true })
  expect(stepList([], 1, { openIndex: -1, cursor: -1, switchOpen: true })).toBeNull()
})

test('keyPageForRoute and keyColumns cover every page', () => {
  expect(keyPageForRoute('proposal')).toBe('inbox')
  expect(keyPageForRoute('download')).toBe('downloads')
  expect(keyPageForRoute('album')).toBe('library')
  expect(keyColumns('library')).toHaveLength(3)
  expect(keyColumns('inbox')).toHaveLength(3)
})
