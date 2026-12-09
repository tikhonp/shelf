<script setup lang="ts">
import { computed, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import type { Source, WrapperState } from '../api/types'
import AccountSettings from '../components/AccountSettings.vue'
import AgentsPanel from '../components/AgentsPanel.vue'
import BuildInfo from '../components/BuildInfo.vue'
import DensityChoice from '../components/DensityChoice.vue'
import Icon from '../components/Icon.vue'
import LogView from '../components/LogView.vue'
import NoticeChoice from '../components/NoticeChoice.vue'
import NoticeSlot from '../components/NoticeSlot.vue'
import PartCard from '../components/PartCard.vue'
import SignIn from '../components/SignIn.vue'
import { sourceLamp, useMinute, usePhone } from '../lib/async'
import { ago, count } from '../lib/format'
import { blurActiveInput, useKeys } from '../lib/keys'
import { useDownloads } from '../stores/downloads'
import { useLibrary } from '../stores/library'
import { useSources } from '../stores/sources'
import { useStatus } from '../stores/status'
import { useTheme } from '../stores/theme'

const route = useRoute(), router = useRouter(), phone = usePhone(), now = useMinute()
const downloads = useDownloads(), sources = useSources(), status = useStatus(), library = useLibrary(), theme = useTheme()
onMounted(() => void status.check({ musicbrainz: true }))

const signingIn = computed(() => !!downloads.enabled && route.query.signin === '1')
const openSignIn = () => void router.push({ query: { signin: '1' } }), closeSignIn = () => void router.replace({ query: {} })
useKeys([
  { key: 'Escape', inInput: true, run: () => {
    if (blurActiveInput()) return true
    if (signingIn.value) { closeSignIn(); return true }
    return false
  } },
  { key: 'r', run: () => { void status.check({ musicbrainz: true }); return true } },
])
const stateWords: Record<WrapperState, string> = { starting: 'WRAPPER STARTING', running: 'WRAPPER RUNNING', signed_out: 'WRAPPER SIGNED OUT', signing_in: 'WRAPPER SIGNING IN', awaiting_code: 'WAITING FOR THE CODE', error: 'WRAPPER ERROR' }

const apple = computed(() => sources.byId('applemusic')), qobuz = computed(() => sources.byId('qobuz'))
const others = computed(() => sources.list.filter((s) => s.id !== 'applemusic' && s.id !== 'qobuz'))
const canSignIn = computed(() => !!apple.value?.enabled && status.wrapper?.state !== 'running')
const appleLines = computed(() => {
  if (!apple.value?.enabled) return ['NOT SET UP']
  const w = status.wrapper
  return !w ? [status.wrapperAnswers ? 'READING THE WRAPPER' : "WRAPPER DOESN'T ANSWER"] : [stateWords[w.state], ...(w.storefront ? [`STOREFRONT ${w.storefront.toUpperCase()}`] : [])]
})
const qobuzDetail = computed(() => (qobuz.value?.health.detail ?? {}) as { label?: string; proxy?: boolean })
const qobuzNote = computed(() => qobuzDetail.value.label ? `${qobuzDetail.value.label} subscription · proxy ${qobuzDetail.value.proxy ? 'on' : 'off'}` : (qobuz.value?.enabled ? '' : 'No token'))
const qobuzLines = computed(() => !qobuz.value?.enabled ? ['NOT SET UP'] : [qobuz.value.health.ok ? 'TOKEN WORKS' : (qobuz.value.health.message || 'TOKEN FAILED').toUpperCase()])
const navidromeLines = computed(() => {
  const s = status.scan; if (!s?.enabled) return ['NOT SET UP']; if (!s.ok) return [(s.message || "DOESN'T ANSWER").toUpperCase()]
  return [`ONLINE · ${s.latency_ms} MS`, s.scanning ? `SCANNING · ${s.count}` : s.last_scan ? `LAST SCAN ${ago(s.last_scan, now.value).toUpperCase()}` : 'NO SCAN YET']
})
const navidromeLamp = computed(() => (!status.scan?.enabled ? 'off' : status.scan.ok ? 'ok' : 'bad'))
const telegramLines = computed(() => !status.telegram?.enabled ? ['NOT SET UP'] : [status.telegram.connected ? 'CONNECTED' : 'NOT CONNECTED', `ANSWERS ${count(status.telegram.users, 'user')}`.toUpperCase()])
const telegramLamp = computed(() => (!status.telegram?.enabled ? 'off' : status.telegram.connected ? 'ok' : 'bad'))
const mbDown = computed(() => status.musicbrainz?.ok === false)
const libraryLamp = computed(() => (library.index?.error ? 'bad' : library.index?.indexing ? 'run' : mbDown.value ? 'warn' : 'ok'))
const libraryLines = computed(() => {
  const i = library.index; if (!i) return []; if (i.error) return [i.error.toUpperCase()]
  const mb = status.musicbrainz
  return [i.indexing ? `INDEXING · ${i.read} FILES READ` : 'INDEXED', `${count(i.albums, 'album')} · ${count(i.tracks, 'track')}`.toUpperCase(), ...(mb ? [mb.ok ? `MUSICBRAINZ ANSWERS · ${mb.latency_ms} MS` : mb.message.toUpperCase()] : [])]
})
const otherLines = (s: Source) => [s.enabled ? (s.health.ok ? 'WORKS' : (s.health.message ?? 'FAILED').toUpperCase()) : 'NOT SET UP']
</script>

<template>
  <SignIn v-if="signingIn && phone" @close="closeSignIn" />
  <div v-else :class="phone ? 'stack' : 'status-scroll col g16'">
    <NoticeSlot v-if="!phone && downloads.enabled" class="desk-col" />
    <component :is="phone ? 'section' : 'div'" :class="phone ? 'win' : 'col g16 desk-col'" :aria-label="phone ? 'Status' : undefined">
      <div v-if="phone" class="tb"><h1>Status</h1><span class="stripes"></span><button type="button" class="wbtn" aria-label="Check again" title="Check again" @click="status.check({ musicbrainz: true })"><Icon name="scan" /></button></div>
      <div :class="phone ? 'vscroll' : 'col g16'">
        <template v-if="downloads.enabled">
          <PartCard v-if="qobuz" name="Qobuz" :lamp="sourceLamp(qobuz)" :note="qobuzNote" :lines="qobuzLines">
            <template v-if="!qobuz.health.ok" #text>
              <div :class="phone ? 'col g4' : 'note replace'"><div class="col g4"><strong v-if="!phone" class="px small-h">Replace the token</strong><ol class="steps" :class="{ sub: !phone }"><li>Sign in at play.qobuz.com in a browser.</li><li>Copy the user auth token from the web player's local storage.</li><li>Put it in <code class="mono">SHELF_QOBUZ_TOKEN</code> and restart Shelf.</li></ol></div></div>
            </template>
          </PartCard>
          <PartCard v-if="apple" name="Apple Music" :lamp="sourceLamp(apple)" :note="phone ? 'The wrapper' : 'The wrapper, for decryption'" :lines="appleLines">
            <template v-if="phone && canSignIn" #text><p class="t2">{{ apple.health.message }}</p></template>
            <template v-if="apple.enabled" #keys><button v-if="canSignIn" type="button" class="key sun" @click="openSignIn"><Icon name="user" />Sign in</button><button type="button" class="key" @click="status.restart().then(status.applyWrapper).catch(() => {})">Restart</button></template>
            <LogView v-if="apple.enabled" wrapper />
          </PartCard>
          <PartCard v-for="s in others" :key="s.id" :name="s.name" :lamp="sourceLamp(s)" :lines="otherLines(s)" />
        </template>
        <div :class="{ pair: !phone }">
          <PartCard name="Navidrome" :lamp="navidromeLamp" :note="status.scan?.address" :lines="navidromeLines"><template v-if="status.scan?.enabled" #keys><button type="button" class="key" :disabled="status.scan.scanning" @click="status.startScan()">Scan now</button></template></PartCard>
          <PartCard v-if="downloads.enabled" name="Telegram" :lamp="telegramLamp" :note="status.telegram?.username ? `@${status.telegram.username}` : ''" :lines="telegramLines" />
          <PartCard v-if="library.index" name="Library" :lamp="libraryLamp" :lines="libraryLines"><template v-if="mbDown" #text><p class="t2">Editing and saving still work. Suggestions from MusicBrainz are missing until it answers.</p></template></PartCard>
        </div>
        <AgentsPanel />
        <NoticeChoice v-if="downloads.enabled" />
        <DensityChoice v-if="!phone" />
        <AccountSettings />
        <section v-if="phone" class="smod" aria-label="Theme">
          <div class="smod-h"><h2>Theme</h2></div>
          <div class="segk block" role="radiogroup" aria-label="Theme"><button type="button" role="radio" :aria-checked="!theme.day" @click="theme.day = false">Night</button><button type="button" role="radio" :aria-checked="theme.day" @click="theme.day = true">Day</button></div>
        </section>
        <BuildInfo :last="phone" />
      </div>
    </component>
    <NoticeSlot v-if="phone && downloads.enabled" />
    <SignIn v-if="!phone && signingIn" @close="closeSignIn" />
  </div>
</template>

<style scoped>
.rs .status-scroll { flex: 1; min-height: 0; margin: 0 14px; padding: 20px calc(var(--gutter) - 14px) 28px; overflow-y: auto; scrollbar-width: thin; scrollbar-color: var(--line) transparent; }
.rs .desk-col { width: 100%; max-width: 1240px; margin: 0 auto; }
.rs .pair { display: grid; grid-template-columns: repeat(auto-fit, minmax(340px, 1fr)); gap: 16px; }
.rs .pair :deep(.plate) { min-height: 44px; } .rs .steps { display: flex; flex-direction: column; gap: 4px; margin: 0; padding-left: 20px; color: var(--text-2); }
.rs code { color: var(--text); } .rs .replace { flex: 1 1 360px; border-color: var(--red); }
</style>
