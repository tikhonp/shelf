import { enableAutoUnmount } from '@vue/test-utils'
import { afterEach } from 'vitest'

// Unmount every test's component tree after it finishes so live intervals
// (such as useNow) cannot re-render old apps and hijack Pinia's active instance.
enableAutoUnmount(afterEach)

// Recent Node versions define a global localStorage that is empty without a
// file behind it, and it hides jsdom's, so tests get their own.
const data = new Map<string, string>()

Object.defineProperty(globalThis, 'localStorage', {
  configurable: true,
  value: {
    getItem: (k: string) => data.get(k) ?? null,
    setItem: (k: string, v: string) => void data.set(k, v),
    removeItem: (k: string) => void data.delete(k),
    clear: () => data.clear(),
  },
})

// jsdom logs "Not implemented" when tests play or pause an <audio> element.
if (typeof HTMLMediaElement !== 'undefined') {
  Object.defineProperty(HTMLMediaElement.prototype, 'play', {
    configurable: true,
    writable: true,
    value: () => Promise.resolve(),
  })
  Object.defineProperty(HTMLMediaElement.prototype, 'pause', {
    configurable: true,
    writable: true,
    value: () => {},
  })
}
