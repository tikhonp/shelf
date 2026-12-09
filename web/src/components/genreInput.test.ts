import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'
import { defineComponent, h, ref } from 'vue'
import { stubApi } from '../testing/api'
import GenreInput from './GenreInput.vue'

const genres = {
  ready: true,
  genres: [
    { name: 'Rock', albums: 40 },
    { name: 'Jazz', albums: 30 },
    { name: 'Jazz-Rock', albums: 14 },
    { name: 'Post-Punk', albums: 10 },
  ],
}

beforeEach(() => setActivePinia(createPinia()))
afterEach(() => vi.unstubAllGlobals())

function mountGenre(initial = '', over: Record<string, unknown> = {}, extraProps: Record<string, unknown> = {}) {
  stubApi({ '/api/library/genres': genres, ...over })
  const val = ref(initial)
  const Host = defineComponent(() => () =>
    h('div', { class: 'rs' }, [
      h(GenreInput, {
        modelValue: val.value,
        inputClass: 'lib-in',
        'onUpdate:modelValue': (next: string) => { val.value = next },
        ...extraProps,
      }),
    ]),
  )
  const w = mount(Host, { attachTo: document.body })
  return { w, val }
}

test('suggests existing library genres in a dropdown and picks with keyboard or click', async () => {
  const { w, val } = mountGenre('')
  await flushPromises()
  const input = w.get('input')
  await input.trigger('focus')
  expect(w.findAll('[role="option"]').map((o) => o.text())).toEqual(['Rock40', 'Jazz30', 'Jazz-Rock14', 'Post-Punk10'])

  await input.setValue('jazz')
  expect(w.findAll('[role="option"]').map((o) => o.text())).toEqual(['Jazz30', 'Jazz-Rock14'])

  // ArrowDown moves through options and Enter picks the highlighted genre.
  await input.trigger('keydown', { key: 'ArrowDown' })
  await input.trigger('keydown', { key: 'ArrowDown' })
  await input.trigger('keydown', { key: 'Enter' })
  expect(val.value).toBe('Jazz-Rock')
  expect(w.find('[role="listbox"]').exists()).toBe(false)
  expect(w.find('.genre-hint').exists()).toBe(false)
  w.unmount()
})

test('marks unknown genres and possible typos below the input with one-click fix', async () => {
  const { w, val } = mountGenre('')
  await flushPromises()
  const input = w.get('input')

  // Possible typo (space instead of hyphen).
  await input.setValue('jazz rock')
  expect(w.get('.genre-hint').text()).toContain('Not in library. Possible typo? Library has Jazz-Rock (14 albums).')
  expect(w.findAll('[role="option"]').map((o) => o.text())).toEqual(['Jazz-Rock14'])

  // Clicking the suggestion in the hint fixes the value and clears the mark.
  await w.get('.genre-hint button.link').trigger('click')
  expect(val.value).toBe('Jazz-Rock')
  expect(w.find('.genre-hint').exists()).toBe(false)

  // Capitalization difference.
  await input.setValue('rock')
  expect(w.get('.genre-hint').text()).toContain('Not in library. Library uses Rock (40 albums).')

  // Brand-new genre not in library.
  await input.setValue('Krautrock')
  expect(w.get('.genre-hint').text()).toContain('New genre, not in library yet.')
  expect(w.find('[role="listbox"]').exists()).toBe(false)
  w.unmount()
})

test('Escape closes an open genre dropdown without propagating, then propagates when closed', async () => {
  const { w } = mountGenre('')
  await flushPromises()
  const input = w.get('input')
  await input.trigger('focus')
  expect(w.find('[role="listbox"]').exists()).toBe(true)

  const seen: boolean[] = []
  const onDoc = (e: KeyboardEvent) => seen.push(e.defaultPrevented)
  document.addEventListener('keydown', onDoc)

  await input.trigger('keydown', { key: 'Escape' })
  expect(w.find('[role="listbox"]').exists()).toBe(false)
  expect(seen).toEqual([])

  await input.trigger('keydown', { key: 'Escape' })
  expect(seen).toEqual([false])

  document.removeEventListener('keydown', onDoc)
  w.unmount()
})

test('hides dropdown and marks when index is not ready or field is read-only', async () => {
  const { w: notReady } = mountGenre('jazz rock', { '/api/library/genres': { ready: false, genres: [] } })
  await flushPromises()
  await notReady.get('input').trigger('focus')
  expect(notReady.find('[role="listbox"]').exists()).toBe(false)
  expect(notReady.find('.genre-hint').exists()).toBe(false)
  notReady.unmount()

  const { w: ro } = mountGenre('jazz rock', {}, { readonly: true })
  await flushPromises()
  await ro.get('input').trigger('focus')
  expect(ro.find('[role="listbox"]').exists()).toBe(false)
  expect(ro.find('.genre-hint').exists()).toBe(false)
  ro.unmount()
})

test('ignores ArrowDown and Enter while IME composition is active', async () => {
  const { w, val } = mountGenre('')
  await flushPromises()
  const input = w.get('input')
  await input.trigger('focus')
  expect(w.find('[role="listbox"]').exists()).toBe(true)

  const down = new KeyboardEvent('keydown', { key: 'ArrowDown', cancelable: true, isComposing: true })
  input.element.dispatchEvent(down)
  const enter = new KeyboardEvent('keydown', { key: 'Enter', cancelable: true, isComposing: true })
  input.element.dispatchEvent(enter)
  await flushPromises()

  expect(down.defaultPrevented).toBe(false)
  expect(enter.defaultPrevented).toBe(false)
  expect(val.value).toBe('')
  w.unmount()
})

test('validates combined genre tags per segment and replaces only the flagged segment', async () => {
  const { w, val } = mountGenre('Jazz; Rock')
  await flushPromises()
  expect(w.find('.genre-hint').exists()).toBe(false)

  const input = w.get('input')
  await input.setValue('Jazz; jazz rock')
  expect(w.get('.genre-hint').text()).toContain('"jazz rock" is not in library. Possible typo? Library has Jazz-Rock (14 albums).')
  await w.get('.genre-hint button.link').trigger('click')
  expect(val.value).toBe('Jazz; Jazz-Rock')
  expect(w.find('.genre-hint').exists()).toBe(false)

  // Dropdown autocomplete on the second segment replaces only that segment.
  await input.setValue('Jazz; po')
  expect(w.findAll('[role="option"]').map((o) => o.text())).toEqual(['Post-Punk10'])
  await input.trigger('keydown', { key: 'ArrowDown' })
  await input.trigger('keydown', { key: 'Enter' })
  expect(val.value).toBe('Jazz; Post-Punk')
  w.unmount()
})

test('keeps caret on a replaced non-final segment so ArrowDown targets it immediately', async () => {
  const { w, val } = mountGenre('jazz; po')
  await flushPromises()
  const input = w.get('input')

  // Clicking the hint fix for the first segment keeps the caret at the end of "Jazz", not at the end of "po".
  await w.get('.genre-hint button.link').trigger('click')
  await flushPromises()
  expect(val.value).toBe('Jazz; po')
  expect(w.find('[role="listbox"]').exists()).toBe(false)
  expect(input.element.selectionStart).toBe(4)

  // Pressing ArrowDown right away opens suggestions for "Jazz", not "po".
  await input.trigger('keydown', { key: 'ArrowDown' })
  expect(w.findAll('[role="option"]').map((o) => o.text())).toEqual(['Jazz30', 'Jazz-Rock14'])
  await input.trigger('keydown', { key: 'ArrowDown' })
  await input.trigger('keydown', { key: 'Enter' })
  expect(val.value).toBe('Jazz-Rock; po')
  expect(input.element.selectionStart).toBe(9)
  w.unmount()
})

test('teleports dropdown into .rs, preserves focus on listbox mousedown, and keeps ARIA clean', async () => {
  const { w } = mountGenre('jazz rock')
  await flushPromises()
  const input = w.get('input')
  expect(input.attributes('aria-controls')).toBeUndefined()
  expect(w.get('.genre-hint .led').attributes('aria-hidden')).toBe('true')
  expect(w.get('.genre-hint .led').attributes('role')).toBeUndefined()

  await input.trigger('focus')
  const pop = w.get('.genre-pop')
  expect(pop.element.parentElement?.classList.contains('rs')).toBe(true)
  expect(input.attributes('aria-controls')).toBe(pop.attributes('id'))

  const md = new MouseEvent('mousedown', { bubbles: true, cancelable: true })
  pop.element.dispatchEvent(md)
  expect(md.defaultPrevented).toBe(true)
  w.unmount()

  // Clicking a hint fix link from an unfocused input adopts the genre without popping open the dropdown.
  const { w: unfocused, val: uVal } = mountGenre('jazz')
  await flushPromises()
  expect(document.activeElement).not.toBe(unfocused.get('input').element)
  await unfocused.get('.genre-hint button.link').trigger('click')
  await flushPromises()
  expect(uVal.value).toBe('Jazz')
  expect(unfocused.find('[role="listbox"]').exists()).toBe(false)
  unfocused.unmount()
})
