import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { get } from '../api/client'
import type { Format, Source, SourceEvent } from '../api/types'
import { defaultFormat } from '../lib/formats'

export const useSources = defineStore('sources', () => {
  const list = ref<Source[]>([]), loaded = ref(false)
  let loadSeq = 0

  async function load() {
    const seq = ++loadSeq, next = await get<Source[]>('/api/sources')
    if (seq === loadSeq) { list.value = next; loaded.value = true }
  }
  const clear = () => { loadSeq++; list.value = []; loaded.value = false }
  function applyEvent(e: SourceEvent) {
    const s = list.value.find((x) => x.id === e.id)
    if (s) s.health = { ...s.health, ok: e.ok, message: e.message, detail: e.wrapper ?? s.health.detail }
  }

  const byId = (id: string) => list.value.find((s) => s.id === id)
  const name = (id: string) => byId(id)?.name ?? id
  const formats = (id: string): Format[] => byId(id)?.formats ?? []
  const defaultOf = (id: string) => defaultFormat(formats(id))
  const formatLabel = (sourceId: string, format: string) => {
    const fs = formats(sourceId)
    return (fs.find((x) => x.id === format || x.id === `${sourceId}:${format}`) ?? (format ? undefined : defaultFormat(fs)))?.label ?? format
  }

  const enabled = computed(() => list.value.filter((s) => s.enabled))
  const ready = computed(() => enabled.value.filter((s) => s.health.ok))
  const failing = computed(() => enabled.value.filter((s) => !s.health.ok))
  const noneReady = computed(() => loaded.value && ready.value.length === 0)

  return { list, loaded, load, clear, applyEvent, byId, name, formats, defaultOf, formatLabel, enabled, ready, failing, noneReady }
})
