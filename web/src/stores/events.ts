import { defineStore } from 'pinia'
import { ref } from 'vue'
import type { DownloadEvent, LibraryChange, LibraryIndex, RunProgress, ScanEvent, SourceEvent } from '../api/types'
import { useAuth } from './auth'
import { useBulk } from './bulk'
import { useDownloads } from './downloads'
import { useEditor } from './editor'
import { useHistory } from './history'
import { useInbox } from './inbox'
import { useLibrary } from './library'
import { useSources } from './sources'
import { useStatus } from './status'
import { useUpload } from './upload'

const read = <T>(m: Event) => JSON.parse((m as MessageEvent<string>).data) as T

export const useEvents = defineStore('events', () => {
  const connected = ref(false)
  let stream: EventSource | null = null, opened = false

  function reload() {
    const dl = useDownloads().detect(true).then(() => useStatus().check({ retryDetect: false }))
    const lib = useLibrary(), ed = useEditor()
    return Promise.allSettled([
      dl, ed.saving || ed.deleting ? ed.recheck() : ed.reload(true), useBulk().check(),
      lib.loadIndex(), lib.load(), lib.loadFilters(), lib.refreshGenres(), useHistory().load(), useInbox().reload(),
    ]).finally(() => useUpload().recheck())
  }

  const leave = () => { stream?.close(); stream = null; connected.value = false }
  const back = (e: PageTransitionEvent) => { if (e.persisted) connect() }

  function connect() {
    if (stream) return
    window.addEventListener('pagehide', leave)
    window.addEventListener('pageshow', back)
    stream = new EventSource('/api/events')
    stream.onopen = () => { connected.value = true; if (opened) void reload(); opened = true }
    stream.onerror = () => { connected.value = false; void useAuth().check().then(() => { if (useAuth().locked) disconnect() }).catch(() => {}) }
    const on = <T>(topic: string, fn: (v: T) => void) => stream!.addEventListener(topic, (m) => fn(read<T>(m)))
    on<DownloadEvent>('download', (e) => useDownloads().applyEvent(e))
    on<ScanEvent>('scan', (e) => useStatus().applyScan(e))
    on<LibraryIndex>('library', (e) => { if (useLibrary().applyIndex(e)) void useEditor().follow(); useUpload().onIndexEvent(e) })
    on<LibraryChange>('change', (c) => { useEditor().applyChange(c); useHistory().applyChange(c); useInbox().applyLibraryChange(c) })
    on<{ proposal?: number }>('inbox', (e) => useInbox().applyHub(e))
    on<RunProgress>('run', (e) => useBulk().applyRun(e))
    on<{ album: number }>('suggestions', (e) => useEditor().suggestionsChanged(e.album))
    on<SourceEvent>('source', (e) => { useSources().applyEvent(e); useStatus().applyWrapper(e.wrapper) })
  }

  function disconnect() {
    window.removeEventListener('pagehide', leave)
    window.removeEventListener('pageshow', back)
    opened ||= stream !== null
    leave()
  }

  return { connected, connect, disconnect }
})
