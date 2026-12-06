import { defineStore } from 'pinia'
import { ref } from 'vue'
import { errorCode, listOf, type MemoryCorrection, type MemoryDoc, type MemoryLayer } from '../api/agents'
import { ApiError, del, errorText, get, post, put } from '../api/client'

export type LayerFilter = MemoryLayer
export type StatusFilter = 'active' | 'proposed' | 'deleted' | 'all'
export interface Result { ok: boolean; error?: string; stale?: boolean }
const isDoc = (v: unknown): v is MemoryDoc => typeof v === 'object' && v !== null && typeof (v as MemoryDoc).id === 'number' && typeof (v as MemoryDoc).version === 'number'

export const useMemory = defineStore('memory', () => {
  const docs = ref<MemoryDoc[]>([]), layer = ref<LayerFilter>('rule'), status = ref<StatusFilter>('all')
  const loading = ref(false), error = ref(''), next = ref<number | null>(null)
  let seq = 0

  async function fetchPage(append: boolean) {
    if (append && (next.value === null || loading.value)) return
    const n = append ? seq : ++seq; loading.value = true; if (!append) error.value = ''
    try {
      const p = new URLSearchParams({ layer: layer.value, status: status.value, limit: '100', ...(append ? { after: String(next.value) } : {}) })
      const answer = await get<unknown>(`/api/inbox/memory?${p}`); if (n !== seq) return
      const rows = listOf<MemoryDoc>(answer, 'memory')
      docs.value = append ? [...docs.value, ...rows] : rows; next.value = (answer as { next?: number | null })?.next ?? null
    } catch (err) { if (n === seq) error.value = errorText(err) }
    finally { if (n === seq) loading.value = false }
  }
  const load = () => fetchPage(false), more = () => fetchPage(true)
  const show = (l: LayerFilter, s: StatusFilter = status.value) => { layer.value = l; status.value = s; void load() }
  const replace = (doc: MemoryDoc) => { docs.value = docs.value.map((d) => (d.id === doc.id ? doc : d)) }
  async function write(fn: () => Promise<unknown>, doc?: MemoryDoc): Promise<Result> {
    try { const answer = await fn(); if (isDoc(answer) && doc) replace(answer); else await load(); return { ok: true } }
    catch (err) {
      const body = err instanceof ApiError ? (err.body as Record<string, unknown> | undefined) : undefined
      if (errorCode(body) === 'stale_memory') {
        const now = [body?.document, body?.current, body?.memory].find(isDoc); if (now) replace(now); else await load()
        return { ok: false, stale: true, error: 'Someone changed this while you edited. It shows the saved version now; your text is kept, so save again to replace it.' }
      }
      return { ok: false, error: errorText(err) }
    }
  }
  const create = (r: { key: string; title: string; scope: string; body: string }) => write(() => post<MemoryDoc>('/api/inbox/memory', { ...r, layer: 'rule' }))
  const correct = (doc: MemoryDoc, fields: Omit<MemoryCorrection, 'expected_version'>) => write(() => put<MemoryDoc>(`/api/inbox/memory/${doc.id}`, { expected_version: doc.version, ...fields }), doc)
  const confirm = (doc: MemoryDoc) => write(() => post<MemoryDoc>(`/api/inbox/memory/${doc.id}/confirm`, { expected_version: doc.version }), doc)
  const remove = (doc: MemoryDoc) => write(() => del<unknown>(`/api/inbox/memory/${doc.id}?expected_version=${doc.version}`))
  const reset = (layers: MemoryLayer[]) => write(() => post<unknown>('/api/inbox/memory/reset', { layers }))

  return { docs, layer, status, loading, error, next, load, more, show, create, correct, confirm, remove, reset }
})
