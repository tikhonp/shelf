<script setup lang="ts">
import { nextTick, onBeforeUnmount, ref, shallowRef, triggerRef, watch } from 'vue'
import type { LogLine, WrapperLogLine } from '../api/types'
import { clockSeconds } from '../lib/format'
import { useAuth } from '../stores/auth'
import { useStatus } from '../stores/status'

const props = defineProps<{ downloadId?: number; wrapper?: boolean }>()
const status = useStatus()
const raw: LogLine[] = []
const lines = shallowRef<LogLine[]>(raw)
const wLines = shallowRef<WrapperLogLine[]>([])
const box = ref<HTMLElement>()
let stream: EventSource | null = null, timer: ReturnType<typeof setInterval> | undefined, frame: number | null = null, pendingFlush = false, shouldFollow = false, flushToken = 0

const cancelFlush = () => { flushToken++; if (frame !== null && typeof cancelAnimationFrame !== 'undefined') cancelAnimationFrame(frame); frame = null; pendingFlush = false }
const close = () => { stream?.close(); stream = null; shouldFollow = false; cancelFlush() }
const follows = () => { const el = box.value; return !el || el.scrollHeight - el.scrollTop - el.clientHeight < 40 }
const flush = (token?: number) => {
  if (token !== undefined && token !== flushToken) return
  frame = null; pendingFlush = false
  const follow = shouldFollow; shouldFollow = false
  triggerRef(lines)
  if (follow) void nextTick(() => box.value && (box.value.scrollTop = box.value.scrollHeight))
}

function openStream(id: number | undefined) {
  close()
  if (id === undefined) return
  raw.length = 0; shouldFollow = false; triggerRef(lines)
  stream = new EventSource(`/api/downloads/${id}/log`)
  stream.onerror = () => { void useAuth().check().catch(() => {}) }
  stream.addEventListener('line', (m) => {
    if (follows()) shouldFollow = true
    raw.push(JSON.parse((m as MessageEvent<string>).data) as LogLine)
    if (raw.length > 2000) raw.splice(0, raw.length - 2000)
    if (!pendingFlush) {
      pendingFlush = true
      const token = ++flushToken
      if (typeof requestAnimationFrame !== 'undefined') frame = requestAnimationFrame(() => flush(token))
      else void Promise.resolve().then(() => flush(token))
    }
  })
  stream.addEventListener('done', () => { if (pendingFlush) { cancelFlush(); flush() }; close() })
}

async function readWrapper() {
  try {
    const page = await status.wrapperLog(wLines.value.at(-1)?.n ?? 0)
    wLines.value = [...wLines.value, ...page.lines].slice(-200)
  } catch { /* card shows wrapper state */ }
}
function onToggle(e: Event) {
  clearInterval(timer)
  if ((e.target as HTMLDetailsElement).open) { void readWrapper(); timer = setInterval(() => void readWrapper(), 3000) }
}

if (!props.wrapper) {
  watch(() => props.downloadId, openStream, { immediate: true })
  watch(() => useAuth().locked, (locked) => { if (locked) close(); else openStream(props.downloadId) })
}
onBeforeUnmount(() => { close(); clearInterval(timer) })
const tone = (level: string) => (level === 'error' ? 'er' : level === 'warn' ? 'wn' : '')
</script>

<template>
  <details v-if="wrapper" class="tail" @toggle="onToggle">
    <summary class="px t2">Wrapper log</summary>
    <div class="term w-term" role="log" aria-label="Wrapper log, last lines">
      <div v-if="!wLines.length" class="ts">No lines yet.</div>
      <div v-for="l in wLines" :key="l.n"><span class="ts">{{ clockSeconds(l.time) }}</span>  {{ l.text }}</div>
    </div>
  </details>
  <div v-else ref="box" class="term dl-term" role="log" aria-label="Download log" tabindex="0">
    <div v-if="!lines.length" class="ts">No log lines yet.</div>
    <div v-for="(l, i) in lines" :key="i"><span class="ts">{{ clockSeconds(l.time) }}</span>  <span :class="tone(l.level)">{{ l.text }}</span></div>
  </div>
</template>

<style scoped>
.rs .tail { flex: 1 1 100%; min-width: 0; }
.rs summary { min-height: 44px; display: flex; align-items: center; cursor: pointer; font-size: 13px; }
.rs .w-term { max-height: 220px; }
.rs .dl-term { max-height: 280px; }
</style>
