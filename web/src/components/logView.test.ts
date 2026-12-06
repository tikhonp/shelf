import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'
import LogView from './LogView.vue'
import { FakeEventSource } from '../testing/api'

beforeEach(() => {
  setActivePinia(createPinia())
  FakeEventSource.all = []
  vi.stubGlobal('EventSource', FakeEventSource)
})

afterEach(() => {
  vi.unstubAllGlobals()
})

const line = (text: string) => ({ time: '2026-01-01T00:00:00Z', level: 'info', text })

test('does not flush twice when done arrives before the microtask fallback runs', async () => {
  vi.stubGlobal('requestAnimationFrame', undefined)
  vi.stubGlobal('cancelAnimationFrame', undefined)

  const triggers = vi.fn()
  const w = mount(LogView, {
    props: { downloadId: 1 },
    mixins: [{ renderTriggered: triggers }],
  })
  const box = w.get('.dl-term').element as HTMLElement
  Object.defineProperty(box, 'scrollHeight', { value: 400, configurable: true })
  Object.defineProperty(box, 'clientHeight', { value: 100, configurable: true })
  box.scrollTop = 300

  const stream = FakeEventSource.all[0]!
  stream.emit('line', line('first'))
  stream.emit('done', {})
  expect(triggers).toHaveBeenCalledTimes(1)
  expect(stream.closed).toBe(true)

  await flushPromises()
  expect(triggers).toHaveBeenCalledTimes(1)
  expect(w.text()).toContain('first')
  expect(box.scrollTop).toBe(400)
  w.unmount()
})

test('ignores a stale flush callback after switching streams', async () => {
  const frames: FrameRequestCallback[] = []
  vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => {
    frames.push(cb)
    return frames.length
  })
  vi.stubGlobal('cancelAnimationFrame', undefined)

  const triggers = vi.fn()
  const w = mount(LogView, {
    props: { downloadId: 1 },
    mixins: [{ renderTriggered: triggers }],
  })
  const first = FakeEventSource.all[0]!

  first.emit('line', line('from first'))
  expect(frames).toHaveLength(1)

  await w.setProps({ downloadId: 2 })
  const countAfterSwitch = triggers.mock.calls.length
  expect(first.closed).toBe(true)

  frames[0]!(0)
  await flushPromises()
  expect(triggers).toHaveBeenCalledTimes(countAfterSwitch)
  expect(w.text()).not.toContain('from first')
  w.unmount()
})

test('batches bursty lines into one animation frame and cancels it on done', async () => {
  const frames = new Map<number, FrameRequestCallback>()
  let nextId = 1
  const cancelled: number[] = []
  vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => {
    const id = nextId++
    frames.set(id, cb)
    return id
  })
  vi.stubGlobal('cancelAnimationFrame', (id: number) => {
    cancelled.push(id)
    frames.delete(id)
  })

  const triggers = vi.fn()
  const w = mount(LogView, {
    props: { downloadId: 3 },
    mixins: [{ renderTriggered: triggers }],
  })
  const stream = FakeEventSource.all[0]!

  stream.emit('line', line('one'))
  stream.emit('line', line('two'))
  expect(frames.size).toBe(1)
  expect(triggers).toHaveBeenCalledTimes(0)

  const [firstId, firstCb] = [...frames.entries()][0]!
  frames.delete(firstId)
  firstCb(0)
  await flushPromises()
  expect(triggers).toHaveBeenCalledTimes(1)
  expect(w.text()).toContain('one')
  expect(w.text()).toContain('two')

  stream.emit('line', line('final'))
  expect(frames.size).toBe(1)
  const pendingId = [...frames.keys()][0]!
  stream.emit('done', {})
  await flushPromises()
  expect(cancelled).toContain(pendingId)
  expect(triggers).toHaveBeenCalledTimes(2)
  expect(w.text()).toContain('final')
  w.unmount()
})
