import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { errorText, get, post } from '../api/client'
import type { RunPreview, RunProgress, RunSelection } from '../api/types'
import { refusalOf, toggleIn } from '../lib/async'
import { ended } from '../lib/bulk'
import { useEditor } from './editor'
import { useLibrary } from './library'

export const useBulk = defineStore('bulk', () => {
  const selecting = ref(false), panel = ref(false), all = ref(false), starting = ref(false)
  const picked = ref(new Set<number>()), except = ref(new Set<number>())
  const fixes = ref<string[]>([]), preview = ref<RunPreview | null>(null), error = ref(''), run = ref<RunProgress | null>(null)
  let asked = 0

  const library = () => useLibrary()
  const count = computed(() => (all.value ? library().total - except.value.size : picked.value.size))
  const working = computed(() => !!run.value && !ended(run.value))
  const has = (id: number) => (all.value ? !except.value.has(id) : picked.value.has(id))
  const changed = () => { panel.value = count.value > 0 || !!run.value; void load() }
  const clear = () => { picked.value = new Set(); except.value = new Set(); all.value = false; fixes.value = []; preview.value = null; error.value = '' }
  function toggle(id: number) { const s = new Set(all.value ? except.value : picked.value); if (!s.delete(id)) s.add(id); if (all.value) except.value = s; else picked.value = s; changed() }
  const toggleAll = () => { all.value = !all.value; picked.value = new Set(); except.value = new Set(); changed() }
  const toggleSelecting = () => { selecting.value = !selecting.value; if (selecting.value) panel.value = count.value > 0 || !!run.value; else { clear(); if (!run.value) panel.value = false } }
  const selection = (): RunSelection => !all.value ? { albums: [...picked.value] } : (() => { const l = library(); return { all: true, q: l.query, filter: l.filter, folder: l.folder, source: l.source, type: l.type, except: [...except.value] } })()
  const toggleFix = (fix: string) => { fixes.value = toggleIn(fixes.value, fix); void load() }

  async function load() {
    const mine = ++asked; if (!count.value) { preview.value = null; return }
    error.value = ''
    try { const next = await post<RunPreview>('/api/library/runs/preview', { selection: selection(), fixes: fixes.value }); if (mine === asked) preview.value = next }
    catch (err) { if (mine === asked) error.value = errorText(err) }
  }
  async function start() {
    starting.value = true; error.value = ''
    try { run.value = await post<RunProgress>('/api/library/runs', { selection: selection(), fixes: fixes.value }) }
    catch (err) { error.value = refusalOf(err)?.error ?? errorText(err) }
    finally { starting.value = false }
  }
  async function cancel() { if (run.value) try { applyRun(await post<RunProgress>(`/api/library/runs/${run.value.id}/cancel`)) } catch (err) { error.value = errorText(err) } }
  function applyRun(r: RunProgress) {
    if (run.value?.id !== r.id && run.value && !ended(run.value)) return
    const was = run.value; run.value = r.kind === 'save' || !ended(r) ? r : null
    if (ended(r) && (!was || !ended(was))) void Promise.allSettled([library().load(), library().loadFilters(), useEditor().reload()])
  }
  async function check() {
    const was = run.value, { run: now } = await get<{ run: RunProgress | null }>('/api/library/runs/current')
    if (now) return applyRun(now)
    if (was && !ended(was)) applyRun(await get<RunProgress>(`/api/library/runs/${was.id}`))
  }
  const close = () => { panel.value = false; if (run.value && ended(run.value)) { run.value = null; selecting.value = false; clear() } }

  return { selecting, panel, all, except, fixes, preview, error, run, starting, count, working, has, toggle, toggleAll, toggleSelecting, toggleFix, load, start, cancel, applyRun, check, close }
})
