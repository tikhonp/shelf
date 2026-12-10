<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import type { Item, Kind, Ref, SearchType } from '../api/types'
import DetectError from '../components/DetectError.vue'
import DownloadDeck from '../components/DownloadDeck.vue'
import ItemPanel from '../components/ItemPanel.vue'
import NoticeSlot from '../components/NoticeSlot.vue'
import QueueShelf from '../components/QueueShelf.vue'
import SearchWindow from '../components/SearchWindow.vue'
import { itemKey, usePhone } from '../lib/async'
import { blurActiveInput, stepList, useKeys } from '../lib/keys'
import { useDownloads } from '../stores/downloads'
import { useSearch } from '../stores/search'
import { useStatus } from '../stores/status'

const route = useRoute(), router = useRouter(), phone = usePhone()
const search = useSearch(), downloads = useDownloads(), status = useStatus()
const cursor = ref(-1), lastOpen = ref(0), win = ref<InstanceType<typeof SearchWindow>>()

const q = computed(() => (typeof route.query.q === 'string' ? route.query.q : ''))
const type = computed(() => (typeof route.query.type === 'string' ? route.query.type : undefined))

watch(() => downloads.enabled, (on) => { if (on === false) void router.replace('/library') }, { immediate: true })
async function retryDetect() { await downloads.detect(); if (downloads.enabled) void status.check() }

watch([() => downloads.enabled, q, type], ([on, text, t]) => {
  if (on !== true) return
  if (!text) { if (search.ran) void router.replace({ query: { ...route.query, q: search.ran, type: search.type } }); return }
  cursor.value = -1
  void search.fromRoute(text, t)
}, { immediate: true })

const openRef = computed<Ref | null>(() => {
  const m = typeof route.query.open === 'string' ? route.query.open.match(/^([^:]+):([^:]+):(.+)$/) : null
  return m ? { source: m[1]!, kind: m[2] as Kind, id: m[3]! } : null
})
const openIndex = computed(() => {
  const r = openRef.value
  if (!r) return -1
  const k = `${r.source}:${r.kind}:${r.id}`
  return search.items.findIndex((it) => itemKey(it) === k)
})
watch(openIndex, (i) => { if (i >= 0) { cursor.value = i; lastOpen.value = i } }, { immediate: true })
watch(() => search.items.length, (n) => { if (cursor.value >= n) cursor.value = n - 1 })

function go(text: string) {
  if (!text) { if (search.ran || search.link) search.clear(); cursor.value = -1 }
  else if (text === q.value && search.ran === text && (!type.value || type.value === search.type)) return
  const { q: _q, open: _o, ...rest } = route.query
  void router.replace({ query: text ? { ...rest, q: text, type: search.type } : rest })
}
const open = (it: Item) => void router.push({ query: { ...route.query, open: `${it.ref.source}:${it.ref.kind}:${it.ref.id}` } })
function closePanel() { const { open: _o, ...rest } = route.query; void router.replace({ query: rest }) }
function setType(t: SearchType) { search.setType(t); cursor.value = -1; if (q.value) void router.replace({ query: { ...route.query, type: t } }) }
const findArtist = (name: string) => void router.push({ path: '/search', query: { q: name, type: 'artist' } })

function step(delta: -1 | 1): boolean {
  const res = stepList(search.items, delta, { openIndex: openIndex.value, cursor: cursor.value, lastOpenIndex: lastOpen.value, switchOpen: !!openRef.value })
  if (!res) return false
  win.value?.blurRows()
  cursor.value = res.index
  if (res.open) open(res.item)
  return true
}
useKeys([
  { key: 'Escape', inInput: true, run: () => {
    if (blurActiveInput()) return true
    if (openRef.value) { closePanel(); return true }
    if (cursor.value >= 0) { cursor.value = -1; return true }
    return false
  } },
  { key: '/', run: () => { win.value?.focus(); return true } },
  { key: 'ArrowUp', run: () => step(-1) },
  { key: 'ArrowDown', run: () => step(1) },
  { key: 'k', run: () => step(-1) },
  { key: 'j', run: () => step(1) },
  { key: 'Enter', run: () => { const it = search.items[cursor.value]; if (!it || openIndex.value === cursor.value) return false; open(it); return true } },
], { enabled: () => downloads.enabled === true })
onMounted(() => { if (downloads.enabled === null) void downloads.detect() })
</script>

<template>
  <DetectError v-if="downloads.enabled === null && downloads.detectError" title="Search" :error="downloads.detectError" :busy="downloads.detecting" back-to="/library" @retry="retryDetect" />
  <template v-else-if="downloads.enabled">
    <div v-if="phone" class="stack">
      <ItemPanel v-if="openRef" :item-ref="openRef" @close="closePanel" @open="open" />
      <SearchWindow v-else ref="win" v-model:cursor="cursor" :narrow="false" @go="go" @open="open" @artist="findArtist" @type="setType" />
      <NoticeSlot />
    </div>
    <div v-else class="page">
      <SearchWindow ref="win" v-model:cursor="cursor" :narrow="!!openRef" @go="go" @open="open" @artist="findArtist" @type="setType" />
      <aside v-if="openRef || downloads.busy || downloads.deskNotice" class="page-side">
        <NoticeSlot />
        <ItemPanel v-if="openRef" :item-ref="openRef" @close="closePanel" @open="open" />
        <template v-else>
          <section v-if="downloads.running.length" class="win dl-now" aria-label="Current download">
            <div class="tb"><h2>Current download</h2><span class="stripes"></span></div>
            <div class="vscroll col g12 pad"><DownloadDeck v-for="d in downloads.running" :key="d.id" :download="d" /></div>
          </section>
          <section v-if="downloads.queued.length" class="win dl-queue" aria-label="Queue">
            <div class="tb"><h2>Queue · {{ downloads.queued.length }}</h2><span class="stripes"></span></div>
            <div class="vscroll pad"><QueueShelf /></div>
          </section>
        </template>
      </aside>
    </div>
  </template>
</template>

<style scoped>
.rs .dl-now { flex: 0 1 auto; }
.rs .dl-queue { flex: 1 1 auto; }
.rs .dl-now + .dl-queue { flex: 1 1 0; min-height: min(140px, 35dvh); }
@media (max-width: 1100px) {
  .rs .page > .page-side:has(> .dl-now) { max-height: none; overflow: visible; }
  .rs .dl-now, .rs .dl-now + .dl-queue { flex: 0 0 auto; min-height: 0; max-height: calc(100dvh - 110px); }
}
</style>
