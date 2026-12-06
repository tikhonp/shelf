<script setup lang="ts">
import { nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'

const props = defineProps<{ load: () => unknown; count: number; busy?: boolean }>()
const el = ref<HTMLElement | null>(null), reading = ref(false), stalled = ref(typeof IntersectionObserver === 'undefined')
let observer: IntersectionObserver | null = null, seen = false

function scroller(node: HTMLElement): HTMLElement | null {
  for (let p = node.parentElement; p; p = p.parentElement) if (/(auto|scroll|overlay)/.test(getComputedStyle(p).overflowY)) return p
  return null
}

function watchEnd() {
  observer?.disconnect(); observer = null
  if (stalled.value || !el.value) return
  observer = new IntersectionObserver((entries) => { seen = entries.some((e) => e.isIntersecting); if (seen) void read() }, { root: scroller(el.value), rootMargin: '0px 0px 600px 0px' })
  observer.observe(el.value)
}

async function read() {
  if (reading.value || stalled.value || props.busy) return
  const before = props.count
  reading.value = true
  try { await props.load() } catch { /* store reports errors */ } finally { reading.value = false }
  if (props.count === before) { stalled.value = true; watchEnd() }
}

const again = () => { stalled.value = false; void read() }
watch(() => props.count, () => { stalled.value = typeof IntersectionObserver === 'undefined'; void nextTick(watchEnd) })
watch(() => props.busy, (now) => { if (!now && seen) void nextTick(watchEnd) })
onMounted(watchEnd)
onBeforeUnmount(() => observer?.disconnect())
</script>

<template>
  <div ref="el" class="scroll-more">
    <button v-if="stalled" type="button" class="key block" :disabled="reading || busy" @click="again">Load more</button>
    <p v-else-if="reading || busy" class="t3 sm center" role="status">Loading more...</p>
  </div>
</template>

<style scoped>
.rs .scroll-more { min-height: 1px; }
</style>
