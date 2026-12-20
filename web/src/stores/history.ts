import { defineStore } from 'pinia'
import { ref } from 'vue'
import { del, errorText, get, post } from '../api/client'
import type { ChangeConflict, LibraryChange } from '../api/types'
import { mergeById, refusalOf } from '../lib/async'
import { ended } from '../lib/bulk'
import { useEditor } from './editor'

interface Page { changes: LibraryChange[]; next: number | null }

export const useHistory = defineStore('history', () => {
  const changes = ref<LibraryChange[]>([]), next = ref<number | null>(null), loading = ref(false), error = ref('')
  const details = ref<Record<number, LibraryChange>>({}), running = ref<Record<number, number>>({})
  const conflicts = ref<Record<number, ChangeConflict[]>>({}), album = ref<number | null>(null)
  let moreInFlight: { key: string; promise: Promise<void> } | null = null

  const busy = (c: LibraryChange) => Object.values(running.value).includes(c.id)
  const url = (path: string, ...params: string[]) => { const q = [...params, album.value === null ? '' : `album=${album.value}`].filter(Boolean).join('&'); return q ? `${path}?${q}` : path }

  async function load(scope?: number | null) {
    if (scope !== undefined && scope !== album.value) { album.value = scope; changes.value = []; next.value = null; details.value = {}; moreInFlight = null }
    const asked = album.value; loading.value = true; error.value = ''
    try { const page = await get<Page>(url('/api/library/history')); if (asked === album.value) { changes.value = page.changes; next.value = page.next } }
    catch (err) { if (asked === album.value) error.value = errorText(err) }
    finally { if (asked === album.value) loading.value = false }
  }
  function more(): Promise<void> {
    const cursor = next.value; if (cursor === null) return Promise.resolve()
    const asked = album.value, key = `${asked ?? 'all'}:${cursor}`
    if (moreInFlight?.key === key) return moreInFlight.promise
    const promise = get<Page>(url('/api/library/history', `before=${cursor}`))
      .then((page) => { if (asked === album.value && next.value === cursor) { changes.value = mergeById(changes.value, page.changes); next.value = page.next } })
      .finally(() => { if (moreInFlight?.key === key) moreInFlight = null })
    return (moreInFlight = { key, promise }).promise
  }
  async function open(id: number) { const asked = album.value, c = await get<LibraryChange>(url(`/api/library/changes/${id}`)); if (asked === album.value) details.value = { ...details.value, [id]: c } }
  async function reverse(c: LibraryChange, confirm: string[] = []) {
    error.value = ''; const { [c.id]: _, ...rest } = conflicts.value; conflicts.value = rest; const editor = useEditor()
    try {
      const job = await post<LibraryChange>(`/api/library/changes/${c.id}/${c.undone ? 'redo' : 'undo'}`, confirm.length ? { confirm } : undefined)
      running.value = { ...running.value, [job.id]: c.id }; if (confirm.length) editor.cancelAsks()
    } catch (err) {
      const refusal = refusalOf(err)
      if (refusal?.reason === 'confirm') { editor.ask(refusal.confirm ?? [], (n) => reverse(c, n), c.undone ? 'Redo anyway' : 'Undo anyway'); return }
      if (confirm.length) editor.cancelAsks(); error.value = refusal?.error ?? errorText(err)
    }
  }
  function applyChange(c: LibraryChange) {
    if (!ended(c)) return
    const save = running.value[c.id]
    if (save === undefined) { if (c.run || c.kind === 'delete' || c.kind === 'upload' || changes.value.some((x) => x.id === c.id)) void load(); return }
    const { [c.id]: _, ...rest } = running.value; running.value = rest
    if (c.conflicts.length) conflicts.value = { ...conflicts.value, [save]: c.conflicts }
    if (c.state === 'failed') error.value = c.error
    void load(); void useEditor().afterReverse(c)
  }
  const clear = async () => { await del('/api/library/history'); changes.value = []; next.value = null; details.value = {}; moreInFlight = null }

  return { changes, next, loading, error, details, running, conflicts, album, busy, load, more, open, reverse, applyChange, clear }
})
