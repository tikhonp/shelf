<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { sourceLamp, useNow, usePhone } from '../lib/async'
import { ago, clock } from '../lib/format'
import { keyPageForRoute, useChord, useKeys } from '../lib/keys'
import { useBulk } from '../stores/bulk'
import { useDownloads } from '../stores/downloads'
import { useEvents } from '../stores/events'
import { useHelp } from '../stores/help'
import { useInbox } from '../stores/inbox'
import { useSettings } from '../stores/settings'
import { useSources } from '../stores/sources'
import { useStatus } from '../stores/status'
import { useTheme } from '../stores/theme'
import { useUpload } from '../stores/upload'
import HelpModal from './HelpModal.vue'
import Icon, { type IconName } from './Icon.vue'

const route = useRoute(), router = useRouter(), phone = usePhone(), now = useNow(), sources = useSources(), downloads = useDownloads(), status = useStatus()
const events = useEvents(), theme = useTheme(), settings = useSettings(), help = useHelp(), bulk = useBulk(), inbox = useInbox(), upload = useUpload()

const tabs = computed<{ to: string; label: string; icon: IconName }[]>(() => [
  { to: '/library', label: 'Library', icon: 'library' },
  ...(inbox.enabled && !phone.value ? [{ to: '/inbox', label: 'Inbox', icon: 'inbox' as IconName }] : []),
  ...(downloads.enabled ? [{ to: '/search', label: 'Search', icon: 'search' as IconName }, { to: '/downloads', label: 'Downloads', icon: 'download' as IconName }] : []),
  { to: '/status', label: 'Status', icon: 'status' },
])
const isOn = (to: string) => route.path.startsWith(to) || (to === '/library' && phone.value && route.path.startsWith('/inbox'))
function lampFor(to: string): string {
  if (to === '/downloads') return downloads.busy ? 'downloads in progress' : ''
  if (to === '/status') return status.attention.join(', ')
  const waiting = inbox.info?.pending ? `${inbox.info.pending} ${inbox.info.pending === 1 ? 'proposal' : 'proposals'} to review` : ''
  return to === '/library' ? [bulk.working ? 'bulk run in progress' : '', upload.active ? 'upload in progress' : '', phone.value ? waiting : ''].filter(Boolean).join(', ') : to === '/inbox' ? waiting : ''
}
const section = computed(() => tabs.value.find((t) => isOn(t.to))?.to), current = computed(() => downloads.running[0])
const two = (n: number) => String(n).padStart(2, '0')
const lastScan = computed(() => { const s = status.scan; return !s?.enabled ? '' : s.scanning ? 'SCANNING' : s.last_scan ? `LAST SCAN ${ago(s.last_scan, now.value).toUpperCase()}` : 'NEVER SCANNED' })
const checked = computed(() => (status.checkedAt ? `Checked ${Math.max(0, Math.round((now.value - status.checkedAt) / 1000))} s ago` : ''))
const lamps = computed(() => [
  ...(downloads.enabled ? sources.list.map((s) => ({ id: s.id, cls: sourceLamp(s), title: s.health.ok ? `${s.name} works` : s.health.message || s.name })) : []),
  ...(status.scan?.enabled ? [{ id: 'navidrome', cls: status.scan.ok ? 'ok' : 'bad', title: status.scan.ok ? 'Navidrome answers' : "Navidrome doesn't answer" }] : []),
])
const lampWords = computed(() => lamps.value.map((l) => l.title).join(', '))

function stepPage(delta: -1 | 1): boolean {
  const list = tabs.value
  if (list.length < 2) return false
  const cur = list.findIndex((t) => isOn(t.to))
  const next = list[((cur < 0 ? 0 : cur) + delta + list.length) % list.length]!
  if (route.path !== next.to) void router.push(next.to)
  return true
}

function pageTarget(k: string): string | null {
  if (k >= '1' && k <= '9') {
    const idx = Number(k) - 1
    return idx < tabs.value.length ? tabs.value[idx]!.to : ''
  }
  if (k === 'l') return '/library'
  if (k === 'i') return inbox.enabled ? '/inbox' : ''
  if (k === 'm') return inbox.enabled ? '/inbox/memory' : ''
  if (k === 's') return downloads.enabled ? '/search' : ''
  if (k === 'd') return downloads.enabled ? '/downloads' : ''
  if (k === 't') return '/status'
  return null
}

useKeys([
  { key: '?', run: (e) => { if (!e.repeat) help.sheet = 'keys' } },
  { key: 'g', run: (e) => { if (!e.repeat) help.sheet = 'guide' } },
  { key: 'ArrowLeft', shift: true, run: () => stepPage(-1) },
  { key: 'ArrowRight', shift: true, run: () => stepPage(1) },
])

useChord('p', (k) => {
  const target = pageTarget(k)
  if (target === null) return false
  if (target && route.path !== target) void router.push(target)
  return true
})

function onWindowDrag(e: DragEvent) {
  if ((upload.open || upload.active) && e.dataTransfer?.types.includes('Files')) e.preventDefault()
}
function onBeforeUnload(e: BeforeUnloadEvent) {
  if (!upload.active) return
  e.preventDefault()
  e.returnValue = ''
}

onMounted(() => {
  events.connect()
  void Promise.allSettled([status.check(), bulk.check(), inbox.detect()])
  window.addEventListener('dragover', onWindowDrag)
  window.addEventListener('drop', onWindowDrag)
  window.addEventListener('beforeunload', onBeforeUnload)
})
onBeforeUnmount(() => {
  events.disconnect()
  help.sheet = null
  window.removeEventListener('dragover', onWindowDrag)
  window.removeEventListener('drop', onWindowDrag)
  window.removeEventListener('beforeunload', onBeforeUnload)
})
</script>

<template>
  <div class="rs desk" :class="{ day: theme.day, console: !phone, compact: !phone && settings.density === 'compact', 'shell-phone': phone, 'shell-desk': !phone }">
    <header v-if="!phone" class="menubar">
      <RouterLink class="brand" to="/" aria-label="Music Shelf"><span class="logo" aria-hidden="true"><i></i><i></i><i></i></span><span class="brand-name">Music Shelf</span></RouterLink>
      <nav class="tabs" aria-label="Main">
        <RouterLink v-for="t in tabs" :key="t.to" class="mb-item" :class="{ on: isOn(t.to) }" :to="t.to" :aria-current="isOn(t.to) ? 'page' : undefined">{{ t.label }}<template v-if="lampFor(t.to)"><span class="led" :title="lampFor(t.to)"></span><span class="sr">, {{ lampFor(t.to) }}</span></template></RouterLink>
      </nav>
      <div class="mb-right">
        <RouterLink v-if="section === '/search' && current" class="mb-item now" to="/downloads"><span class="led rec blink"></span><span class="num">{{ two(current.tracks_done) }}/{{ two(current.tracks_total) }}</span> <span class="ell">{{ current.title }}</span></RouterLink>
        <template v-if="section === '/downloads' && lastScan"><span class="vfd small mb-scan">{{ lastScan }}</span><button type="button" class="key sm" :disabled="status.scan?.scanning" :title="lastScan" @click="status.startScan()"><Icon name="scan" size="s" />Scan now</button></template>
        <template v-if="section === '/status'"><span class="checked sm">{{ checked }}</span><button type="button" class="key sm" :title="checked || 'Check again'" @click="status.check({ musicbrainz: true })">Check again</button></template>
        <span v-if="lamps.length" class="leds" role="img" :aria-label="lampWords"><span v-for="l in lamps" :key="l.id" class="led" :class="l.cls" :title="l.title"></span></span>
        <button type="button" class="key sm icon" aria-label="Help" title="Help" @click="help.sheet = keyPageForRoute(route.name) === 'library' ? 'guide' : 'keys'">?</button>
        <button type="button" class="key sm icon" :aria-label="theme.day ? 'Switch to Night' : 'Switch to Day'" :title="theme.day ? 'Switch to Night' : 'Switch to Day'" @click="theme.day = !theme.day"><Icon :name="theme.day ? 'moon' : 'sun'" /></button>
        <span class="vfd num mb-clock">{{ clock(now) }}</span>
      </div>
    </header>
    <slot />
    <nav v-if="phone" class="dock" aria-label="Main">
      <RouterLink v-for="t in tabs" :key="t.to" :class="{ on: isOn(t.to) }" :to="t.to" :aria-current="isOn(t.to) ? 'page' : undefined"><Icon :name="t.icon" />{{ t.label }}<template v-if="lampFor(t.to)"><span class="led" :title="lampFor(t.to)"></span><span class="sr">, {{ lampFor(t.to) }}</span></template></RouterLink>
    </nav>
    <HelpModal v-if="!phone" />
  </div>
</template>

<style scoped>
.rs .checked { color: #C9CCD2; white-space: nowrap; } .rs .now { max-width: 240px; min-width: 0; overflow: hidden; font-size: 15px; }
@media (max-width: 1360px) { .rs .mb-scan, .rs .checked { display: none; } .rs .now { max-width: 180px; } }
@media (max-width: 1120px) { .rs .brand-name, .rs .now { display: none; } .rs .brand { margin-right: 4px; } .rs .mb-item { padding: 0 10px; } .rs .mb-right { gap: 6px; } .rs .leds { padding: 0 2px; } }
@media (max-width: 900px) { .rs .leds, .rs .mb-clock { display: none; } .rs .tabs { gap: 4px; } .rs .mb-item { padding: 0 8px; font-size: 13px; letter-spacing: .05em; } }
</style>
