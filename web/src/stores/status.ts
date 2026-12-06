import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { ApiError, get, post } from '../api/client'
import type { MusicBrainzState, ScanEvent, ScanState, Telegram, Wrapper, WrapperLogLine } from '../api/types'
import { useDownloads } from './downloads'
import { useLibrary } from './library'
import { useSources } from './sources'

export const useStatus = defineStore('status', () => {
  const scan = ref<ScanState | null>(null), telegram = ref<Telegram | null>(null)
  const musicbrainz = ref<MusicBrainzState | null>(null), wrapper = ref<Wrapper | null>(null)
  const wrapperAnswers = ref(true), checkedAt = ref(0)
  let checkSeq = 0
  const partSeq: Record<string, number> = {}

  function clearDownloadParts() {
    for (const k of Object.keys(partSeq)) partSeq[k] = (partSeq[k] ?? 0) + 1
    useSources().clear(); telegram.value = null; wrapper.value = null; wrapperAnswers.value = true
  }
  async function guarded<T>(path: string, onOk: (v: T) => void, onErr: (err: unknown) => void) {
    const seq = (partSeq[path] = (partSeq[path] ?? 0) + 1), dl = useDownloads(), gen = dl.loadGeneration()
    const stale = () => seq !== partSeq[path] || dl.loadGeneration() !== gen || dl.enabled === false
    try { const next = await get<T>(path); if (!stale()) onOk(next) } catch (err) { if (!stale()) onErr(err) }
  }
  const loadTelegram = () => guarded<Telegram>('/api/telegram', (v) => { telegram.value = v }, (err) => { if (err instanceof ApiError && err.status === 404) telegram.value = null; else throw err })
  const loadWrapper = () => guarded<Wrapper>('/api/applemusic/wrapper', (v) => { wrapper.value = v; wrapperAnswers.value = true }, (err) => { wrapper.value = null; wrapperAnswers.value = !(err instanceof ApiError && err.status === 503) })

  async function check(opts?: { retryDetect?: boolean; musicbrainz?: boolean }) {
    const seq = ++checkSeq, sources = useSources(), dl = useDownloads()
    const baseTasks: Promise<unknown>[] = [get<ScanState>('/api/library/scan').then((v) => { scan.value = v }), useLibrary().loadIndex()]
    if (opts?.musicbrainz) baseTasks.push(get<MusicBrainzState>('/api/library/musicbrainz').then((v) => { musicbrainz.value = v }))
    const base = Promise.allSettled(baseTasks)
    if (dl.enabled === null || ((opts?.retryDetect ?? true) && dl.detectError)) await dl.detect()
    if (seq !== checkSeq) { await base; return }
    if (dl.enabled === false) clearDownloadParts()
    else if (dl.enabled === true) {
      const gen = dl.loadGeneration(); let off = false
      await sources.load().catch((err) => { if (err instanceof ApiError && err.status === 404) { off = true; if (seq === checkSeq && dl.markDisabled(gen)) clearDownloadParts() } })
      if (!off && seq === checkSeq && dl.loadGeneration() === gen) {
        const extra: Promise<unknown>[] = [loadTelegram()]
        if (sources.byId('applemusic')?.enabled) extra.push(loadWrapper())
        await Promise.allSettled(extra)
      }
    }
    await base; if (seq === checkSeq) checkedAt.value = Date.now()
  }

  const applyScan = (e: ScanEvent) => { if (scan.value) scan.value = { ...scan.value, ...e } }
  const applyWrapper = (w: Wrapper | null | undefined) => { if (w) wrapper.value = w }
  const startScan = async () => { await post('/api/library/scan'); if (scan.value) scan.value = { ...scan.value, scanning: true } }
  const login = (username: string, password: string) => post<Wrapper>('/api/applemusic/wrapper/login', { username, password })
  const sendCode = (code: string) => post<Wrapper>('/api/applemusic/wrapper/code', { code })
  const restart = () => post<Wrapper>('/api/applemusic/wrapper/restart')
  const wrapperLog = (after: number) => get<{ lines: WrapperLogLine[] }>(`/api/applemusic/wrapper/log?after=${after}`)
  const attention = computed(() => {
    const out: string[] = []
    if (useDownloads().enabled) {
      const s = useSources()
      out.push(...s.failing.map((x) => x.health.message || `${x.name} doesn't work`))
      if (s.noneReady && !out.length) out.push('No source is ready')
      if (telegram.value?.enabled && !telegram.value.connected) out.push("The Telegram bot isn't connected")
    }
    if (scan.value?.enabled && !scan.value.ok) out.push("Navidrome doesn't answer")
    return out
  })

  return { scan, telegram, musicbrainz, wrapper, wrapperAnswers, checkedAt, loadWrapper, check, applyScan, applyWrapper, startScan, login, sendCode, restart, wrapperLog, attention }
})
