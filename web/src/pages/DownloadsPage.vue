<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import type { Download, DownloadStatus } from '../api/types'
import Cover from '../components/Cover.vue'
import DetectError from '../components/DetectError.vue'
import DownloadDeck from '../components/DownloadDeck.vue'
import DownloadPanel from '../components/DownloadPanel.vue'
import Icon from '../components/Icon.vue'
import NoticeSlot from '../components/NoticeSlot.vue'
import QueueShelf from '../components/QueueShelf.vue'
import ScrollMore from '../components/ScrollMore.vue'
import { toggleIn, useMinute, usePhone } from '../lib/async'
import { ago, downloadResultWord, finishedAt, kindWord, originWord, partialSummary, size, took } from '../lib/format'
import { blurActiveInput, blurInside, stepList, useKeys } from '../lib/keys'
import { useDownloads } from '../stores/downloads'
import { useSources } from '../stores/sources'
import { useStatus } from '../stores/status'

const route = useRoute(), router = useRouter(), phone = usePhone(), now = useMinute(), downloads = useDownloads(), sources = useSources(), status = useStatus()
const cursor = ref(-1), lastOpen = ref(0), histRoot = ref<HTMLElement>(), expanded = ref<number[]>([])
const id = computed(() => (route.params.id ? Number(route.params.id) : undefined)), close = () => void router.push('/downloads')
const failed = computed(() => downloads.failedSince(now.value))
const scanWords = computed(() => { const s = status.scan; return !s?.enabled ? '' : s.scanning ? 'Scanning' : s.last_scan ? `Last scan ${ago(s.last_scan, now.value)}` : 'No scan yet' })
const pillClass = (s: DownloadStatus) => (s === 'running' ? 'run' : s), retryable = (d: Download) => d.status === 'failed' || d.status === 'partial' || d.status === 'canceled'
const isGroup = (d: Download) => d.kind === 'artist' || d.kind === 'label'
const note = (d: Download) => d.status === 'partial' ? [d.artist, partialSummary(d)].filter(Boolean).join(' · ') : d.status === 'skipped' ? 'Already downloaded' : d.error || d.artist
const toggleGroup = async (d: Download) => { const c = expanded.value.includes(d.id); expanded.value = toggleIn(expanded.value, d.id); if (c) { if (id.value !== d.id) downloads.closeDetail(d.id) } else await downloads.loadDetail(d.id).catch(() => {}) }

watch(() => downloads.enabled, (on) => { if (on === false) void router.replace('/library') }, { immediate: true })
watch([id, () => downloads.history], () => {
  if (id.value) {
    const idx = downloads.history.findIndex((d) => d.id === id.value)
    if (idx >= 0) { cursor.value = idx; lastOpen.value = idx }
  } else if (cursor.value >= downloads.history.length) {
    cursor.value = downloads.history.length - 1
  }
}, { immediate: true })
watch(cursor, () => void nextTick(() => (histRoot.value?.querySelector('.row.kc') ?? histRoot.value?.querySelector('.row.cur'))?.scrollIntoView?.({ block: 'nearest' })))
const retryDetect = async () => { await downloads.detect(); if (downloads.enabled) void status.check() }
function step(delta: -1 | 1): boolean {
  const openIndex = id.value ? downloads.history.findIndex((d) => d.id === id.value) : -1
  const res = stepList(downloads.history, delta, { openIndex, cursor: cursor.value, lastOpenIndex: lastOpen.value, switchOpen: !!id.value })
  if (!res) return false
  blurInside(histRoot.value)
  cursor.value = res.index
  if (res.open) void router.push(`/downloads/${res.item.id}`)
  return true
}
useKeys([
  { key: 'Escape', inInput: true, run: () => {
    if (blurActiveInput()) return true
    if (id.value) { close(); return true }
    if (cursor.value >= 0) { cursor.value = -1; return true }
    return false
  } },
  { key: 'ArrowUp', run: () => step(-1) },
  { key: 'ArrowDown', run: () => step(1) },
  { key: 'k', run: () => step(-1) },
  { key: 'j', run: () => step(1) },
  { key: 'Enter', run: () => { const d = downloads.history[cursor.value]; if (!d || id.value === d.id) return false; void router.push(`/downloads/${d.id}`); return true } },
], { enabled: () => downloads.enabled === true })
onMounted(() => { if (downloads.enabled === null) void downloads.detect() })
</script>

<template>
  <DetectError v-if="downloads.enabled === null && downloads.detectError" title="Downloads" :error="downloads.detectError" :busy="downloads.detecting" back-to="/library" @retry="retryDetect" />
  <template v-else-if="downloads.enabled">
    <div v-if="phone" class="stack">
      <DownloadPanel v-if="id" :id="id" @close="close" />
      <section v-else class="win" aria-label="Downloads">
        <div class="tb"><h1>Downloads</h1><span class="stripes"></span><button v-if="status.scan?.enabled" type="button" class="wbtn" :disabled="status.scan.scanning" :aria-label="`Scan the library now. ${scanWords}`" title="Scan now" @click="status.startScan()"><Icon name="scan" /></button></div>
        <div class="vscroll win-scroll">
          <div v-if="downloads.busy" class="counters">
            <div class="panel cell"><div class="px num big">{{ downloads.running.length }}</div><div class="xs t2">running</div></div>
            <div class="panel cell"><div class="px num big">{{ downloads.queued.length }}</div><div class="xs t2">queued</div></div>
            <div class="panel cell"><div class="px num big line g8"><span v-if="failed" class="led bad"></span>{{ failed }}</div><div class="xs t2">failed, 24 hours</div></div>
          </div>
          <DownloadDeck v-for="d in downloads.running" :key="d.id" :download="d" />
          <section v-if="!downloads.busy" class="deck idle"><div class="deck-top"><span class="led off"></span><h2 class="px">Nothing downloading</h2><span class="stripes"></span></div><p class="t2">Download an album, a track or a playlist from Search, and it shows here while it runs.</p><RouterLink class="key block" to="/search">Go to Search</RouterLink></section>
          <section v-if="downloads.queued.length" class="col g8"><h2 class="px sec">Queue · {{ downloads.queued.length }}</h2><QueueShelf /></section>
          <section class="col">
            <h2 class="lib-h flat ph-sec">History</h2>
            <div v-if="downloads.loadError" class="note dl-load-err" role="alert"><span class="led bad"></span><p class="grow">{{ downloads.loadError }}</p><button type="button" class="key sm" :disabled="downloads.detecting" @click="downloads.detect(true)">Retry</button></div>
            <div class="rows ph-list">
              <div v-for="d in downloads.history" :key="d.id" class="row ph-row">
                <Cover :url="d.cover_url" :size="44" />
                <RouterLink class="two plain" :to="`/downloads/${d.id}`">
                  <span class="ttl sm-ttl"><span class="ell">{{ d.title || d.url }}</span></span>
                  <span class="sub ell">{{ [d.artist, sources.name(d.source), finishedAt(d.finished_at, now), `By ${d.author || 'Unknown'}`].filter(Boolean).join(' · ') }}</span>
                  <span class="line g8 extra"><span class="pill" :class="pillClass(d.status)">{{ downloadResultWord(d) }}</span><span class="xs t2 ell">{{ d.status === 'failed' ? d.error : d.status === 'partial' ? partialSummary(d).replace(' tracks', '') : originWord(d.origin, d.origin_user) }}</span></span>
                </RouterLink>
                <button v-if="retryable(d)" type="button" class="key icon" :aria-label="`Retry ${d.title}`" @click="downloads.retry(d.id)"><Icon name="retry" /></button>
              </div>
            </div>
            <ScrollMore v-if="downloads.historyNext !== null" class="more" :load="downloads.loadMore" :count="downloads.history.length" />
          </section>
          <p v-if="scanWords" class="t3 sm center">{{ scanWords }}</p>
        </div>
      </section>
      <NoticeSlot />
    </div>
    <div v-else class="page">
      <div class="page-main col dl-main">
        <div class="counters">
          <div class="lcd row-lcd dl-lcd"><span class="lcd-big num">{{ downloads.running.length }}</span><span class="lcd-l">RUNNING</span></div>
          <div class="lcd row-lcd dl-lcd"><span class="lcd-big num">{{ downloads.queued.length }}</span><span class="lcd-l">QUEUED</span></div>
          <div class="lcd row-lcd dl-lcd"><span class="lcd-big num">{{ failed }}</span><span class="lcd-l">FAILED, 24 HOURS</span></div>
        </div>
        <div v-if="downloads.running.length" class="col g12 dl-decks"><DownloadDeck v-for="d in downloads.running" :key="d.id" :download="d" full /></div>
        <section v-if="!downloads.busy" class="deck idle"><div class="deck-top"><span class="led off"></span><h1 class="px">Nothing downloading</h1><span class="stripes"></span></div><p class="t2">Download an album, a track or a playlist from Search, and it shows here while it runs.</p></section>
        <section class="win hist-win" aria-label="History">
          <div class="tb"><h2>History</h2><span class="stripes"></span></div>
          <div v-if="downloads.loadError" class="note dl-load-err" role="alert"><span class="led bad"></span><p class="grow">{{ downloads.loadError }}</p><button type="button" class="key sm" :disabled="downloads.detecting" @click="downloads.detect(true)">Retry</button></div>
          <div ref="histRoot" class="vscroll hist-scroll">
            <div class="rows hist-rows" role="table" aria-label="History">
              <div class="row thead g-hist" role="row"><span role="columnheader">Finished</span><span role="columnheader">Title</span><span role="columnheader" class="opt">Source</span><span role="columnheader" class="opt">Kind</span><span role="columnheader">Result</span><span role="columnheader" class="r opt">Took</span><span role="columnheader" class="r opt">Size</span><span role="columnheader"><span class="sr">Actions</span></span></div>
              <template v-for="(d, i) in downloads.history" :key="d.id">
                <div class="row g-hist click" :class="{ cur: d.id === id, kc: i === cursor }" role="row" @click="cursor = i; router.push(`/downloads/${d.id}`)">
                  <span role="cell" class="t2 num sm">{{ finishedAt(d.finished_at, now) }}</span>
                  <span role="cell" class="two"><span class="ttl sm-ttl"><span class="ell">{{ d.title || d.url }}</span></span><span class="sub ell" :class="{ 'bad-text': d.status === 'failed' }">{{ note(d) }}</span></span>
                  <span role="cell" class="two opt"><span class="src">{{ sources.name(d.source) }}</span><span class="xs t3">{{ `${originWord(d.origin, d.origin_user)} · By ${d.author || 'Unknown'}` }}</span></span>
                  <span role="cell" class="t2 sm opt">{{ kindWord(d.kind) }}</span>
                  <span role="cell"><span class="pill" :class="pillClass(d.status)">{{ downloadResultWord(d) }}</span></span>
                  <span role="cell" class="r num t2 sm opt">{{ took(d.started_at, d.finished_at) }}</span>
                  <span role="cell" class="r num t2 sm opt">{{ size(d.bytes) }}</span>
                  <span role="cell" class="r line g4 acts"><button v-if="isGroup(d)" type="button" class="key sm icon flat" :aria-expanded="expanded.includes(d.id)" :aria-label="`Albums of ${d.title}`" @click.stop="toggleGroup(d)"><Icon name="chevron" size="s" /></button><button v-if="retryable(d)" type="button" class="key sm" @click.stop="downloads.retry(d.id)"><Icon name="retry" size="s" />Retry</button></span>
                </div>
                <template v-if="expanded.includes(d.id)"><RouterLink v-for="c in downloads.details[d.id]?.children ?? []" :key="c.id" class="row child plain" :to="`/downloads/${c.id}`"><span class="ell">{{ c.title || c.url }}</span><span class="pill" :class="pillClass(c.status)">{{ downloadResultWord(c) }}</span></RouterLink></template>
              </template>
            </div>
            <div v-if="downloads.historyNext !== null" class="pad"><ScrollMore :load="downloads.loadMore" :count="downloads.history.length" /></div>
          </div>
        </section>
      </div>
      <aside v-if="id || downloads.queued.length || downloads.deskNotice" class="page-side">
        <NoticeSlot />
        <DownloadPanel v-if="id" :id="id" class="fill-side" @close="close" />
        <section v-else-if="downloads.queued.length" class="win fill-side" aria-label="Queue"><div class="tb"><h2>Queue · {{ downloads.queued.length }}</h2><span class="stripes"></span></div><div class="vscroll pad"><QueueShelf /></div></section>
      </aside>
    </div>
  </template>
</template>

<style scoped>
.rs .dl-load-err { margin: 12px 14px 0; align-items: center; } .rs .ph-sec, .rs .ph-list { margin: 0 -12px; }
.rs .sec { font-size: 17px; } .rs .more { margin-top: 12px; } .rs .dl-main { gap: 20px; overflow: hidden; } .rs .dl-decks { flex: 0 1 auto; min-height: 0; overflow-y: auto; scrollbar-width: thin; } .rs .dl-decks > :deep(*) { flex: none; } .rs .hist-win { flex: 1 1 auto; min-height: 0; } .rs .dl-decks + .hist-win { flex: 1 1 0; min-height: min(160px, 30dvh); } .rs .hist-scroll { flex: 1 1 auto; min-height: 0; overflow: auto; } .rs .idle { flex: none; } .rs .idle :is(h1, h2) { font-size: 15px; font-weight: 500; }
.rs .counters { flex: none; display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; } .rs .cell { padding: 8px 10px; } .rs .big { font-size: 24px; line-height: 1; }
.rs .dl-lcd { align-items: baseline; padding: 8px 14px; } .rs .dl-lcd .lcd-big { font-size: 30px; } .rs .click { cursor: pointer; } .rs .sm-ttl { font-size: 14px; }
.rs .ph-row { grid-template-columns: 44px minmax(0, 1fr) auto; align-items: start; padding: 10px 12px; } .rs .extra { margin-top: 3px; } .rs .acts { justify-content: flex-end; }
.rs .child { display: flex; justify-content: space-between; gap: 12px; min-height: 44px; padding-left: 84px; }
@media (max-width: 1100px) {
  .rs .page > .dl-main:has(> .dl-decks) { max-height: none; overflow: visible; }
  .rs .dl-decks, .rs .dl-decks + .hist-win { flex: 0 0 auto; min-height: 0; max-height: calc(100dvh - 110px); }
}
@media (max-width: 719px) { .rs .counters { gap: 8px; } }
</style>
