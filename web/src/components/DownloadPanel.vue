<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { RouterLink, useRouter } from 'vue-router'
import { errorText, get } from '../api/client'
import type { DownloadStatus, DownloadTrack, LibraryPage } from '../api/types'
import { baseName, percent, useNow, usePhone } from '../lib/async'
import { clockSeconds, downloadResultWord, elapsed, originWord, resultWord, size, took } from '../lib/format'
import { short } from '../lib/quality'
import { useDownloads } from '../stores/downloads'
import { useSources } from '../stores/sources'
import Cover from './Cover.vue'
import Icon from './Icon.vue'
import Lathe from './Lathe.vue'
import LogView from './LogView.vue'

const props = defineProps<{ id: number }>()
const emit = defineEmits<{ close: [] }>()
const phone = usePhone(), now = useNow(), downloads = useDownloads(), sources = useSources(), router = useRouter(), error = ref('')

async function openInLibrary(folder: string) {
  error.value = ''
  try {
    const page = await get<LibraryPage>(`/api/library/albums?limit=1&folder=${encodeURIComponent(folder)}`)
    if (page.albums[0]) await router.push({ name: 'album', params: { id: page.albums[0].id } })
    else error.value = 'This folder is not in the index yet.'
  } catch (err) { error.value = errorText(err) }
}
watch(() => props.id, async (id, old) => {
  if (old) downloads.closeDetail(old); error.value = ''
  try { await downloads.loadDetail(id) } catch (err) { if (props.id === id) error.value = errorText(err) }
}, { immediate: true })
onBeforeUnmount(() => downloads.closeDetail(props.id))

const detail = computed(() => downloads.details[props.id])
watch(detail, (d) => { if (d) error.value = '' })
const panelError = computed(() => error.value || downloads.detailErrors[props.id] || '')
const d = computed(() => (detail.value ? { ...detail.value, ...downloads.items[props.id] } : undefined))
const active = computed(() => d.value?.status === 'running' || d.value?.status === 'queued')
const retryable = computed(() => d.value?.status === 'failed' || d.value?.status === 'partial' || d.value?.status === 'canceled')
const seconds = computed(() => (d.value?.started_at ? (now.value - Date.parse(d.value.started_at)) / 1000 : 0))
const two = (n: number) => String(n).padStart(2, '0')
const delivered = computed(() => { const t = detail.value?.tracks.find((x) => x.codec); return t ? short(t.codec, t.bit_depth, t.sample_rate) : '—' })
const pillClass = (s: DownloadStatus) => (s === 'running' ? 'run' : s)
const pillText = computed(() => !d.value ? '' : d.value.status === 'partial' ? `${downloadResultWord(d.value)} · ${d.value.tracks_done} of ${d.value.tracks_total}` : downloadResultWord(d.value))
const unavailableNote = computed(() => {
  const v = d.value; if (!v || v.status !== 'partial' || v.tracks_unavailable <= 0) return ''
  const src = sources.name(v.source)
  return v.tracks_unavailable === 1 ? `1 track is not available on ${src}. Retry later if it becomes available.` : `${v.tracks_unavailable} tracks are not available on ${src}. Retry later if more tracks become available.`
})
const trackMap: Record<string, { led: string; text: string }> = { done: { led: 'ok', text: 'Done' }, skipped: { led: 'ok', text: 'Skipped' }, unavailable: { led: 'off', text: 'Unavailable' }, failed: { led: 'bad', text: 'Failed' }, running: { led: 'run blink', text: 'Downloading' } }
const trackState = (t: DownloadTrack) => trackMap[t.status] ?? { led: 'off', text: active.value ? 'Queued' : 'Not fetched' }
</script>

<template>
  <section class="win">
    <div class="tb">
      <button v-if="phone" type="button" class="wbtn" aria-label="Back to Downloads" @click="emit('close')"><Icon name="back" /></button>
      <component :is="phone ? 'h1' : 'h2'" class="num ell">Download {{ id }}</component><span class="stripes"></span>
      <a v-if="d?.url" class="wbtn" :href="d.url" target="_blank" rel="noreferrer" :aria-label="`Open on ${sources.name(d.source)}`"><Icon name="open" /></a>
      <button v-if="!phone" type="button" class="wbtn" aria-label="Close" @click="emit('close')"><Icon name="close" /></button>
    </div>
    <div class="vscroll win-scroll">
      <div v-if="panelError" class="note"><span class="led bad"></span><p>{{ panelError }}</p></div>
      <template v-else-if="d">
        <div class="line g14">
          <Cover :url="d.cover_url" :size="64" />
          <div class="two g4 grow"><span class="ttl big"><span class="ell">{{ d.title || 'Reading the item' }}</span></span><span class="sub">{{ d.artist }}</span><span><span class="pill" :class="pillClass(d.status)">{{ pillText }}</span></span></div>
          <button v-if="retryable" type="button" class="key sun" @click="downloads.retry(d.id)"><Icon name="retry" />Retry</button>
        </div>
        <section v-if="active" class="deck" aria-label="Progress">
          <div class="deck-top"><span class="led rec blink"></span><span class="px">{{ resultWord(d.status) }}</span><span class="stripes"></span></div>
          <div class="line g14 wrap spin-row">
            <Lathe :size="phone ? 136 : 170" :progress="percent(d) / 100" :cover="d.cover_url" :spin="d.status === 'running'" />
            <div class="lcd read" role="img" :aria-label="`${d.tracks_done} of ${d.tracks_total} tracks done, ${elapsed(seconds)} elapsed`">
              <div class="lcd-big num">{{ two(d.tracks_done) }}/{{ two(d.tracks_total) }}</div><div class="lcd-l">TRACKS DONE</div>
              <div class="lcd-big num time">{{ elapsed(seconds) }}</div><div class="lcd-l">ELAPSED</div>
            </div>
          </div>
          <button type="button" class="key block" @click="downloads.cancel(d.id)"><Icon name="close" />Cancel download</button>
        </section>
        <dl class="meta panel" :class="{ wide: !phone }">
          <dt>Source</dt><dd><span class="src">{{ sources.name(d.source) }}</span></dd>
          <dt>Asked by</dt><dd>{{ d.author || 'Unknown' }} · {{ originWord(d.origin, d.origin_user) }}</dd>
          <dt>Format</dt><dd>{{ sources.formatLabel(d.source, d.format) }}</dd><dt>Started</dt><dd class="num">{{ clockSeconds(d.started_at) }}</dd>
          <dt>Delivered</dt><dd class="num">{{ delivered }}</dd><dt>Finished</dt><dd class="num">{{ clockSeconds(d.finished_at) }}</dd>
          <dt>Size</dt><dd class="num">{{ size(d.bytes) }}</dd><dt>Took</dt><dd class="num">{{ took(d.started_at, d.finished_at) }}</dd>
        </dl>
        <div v-if="d.error" class="note" role="status"><span class="led bad"></span><p>{{ d.error }}</p></div>
        <div v-else-if="unavailableNote" class="note" role="status"><span class="led warn"></span><p>{{ unavailableNote }}</p></div>
        <div v-if="d.folder || d.provenance_path" class="panel col g8">
          <template v-if="d.folder"><span class="px t3 small-h">Release folder</span><code class="mono path">{{ d.folder }}</code></template>
          <template v-if="d.provenance_path"><span class="px t3 small-h">Provenance file</span><code class="mono path">{{ d.provenance_path }}</code></template>
          <button v-if="d.folder && (d.status === 'done' || d.status === 'partial')" type="button" class="key sm" @click="openInLibrary(d.folder)">Open in Library</button>
        </div>
        <section v-if="d.children.length" class="col">
          <div class="sec-h"><h3 class="px">Albums</h3><span class="t3 sm num">{{ d.children.length }}</span></div>
          <RouterLink v-for="c in d.children" :key="c.id" class="row kid plain" :to="`/downloads/${c.id}`"><Cover :url="c.cover_url" :size="36" /><span class="ell">{{ c.title || c.url }}</span><span class="pill" :class="pillClass(c.status)">{{ downloadResultWord(c) }}</span></RouterLink>
        </section>
        <section v-if="d.tracks.length" class="col">
          <div class="sec-h"><h3 class="px">Tracks</h3><span class="t3 sm num">{{ d.tracks.length }}</span></div>
          <div class="rows" role="table" aria-label="Tracks">
            <div v-for="t in d.tracks" :key="t.position" class="row trk" role="row">
              <span role="cell" class="t3 num r xs">{{ t.position }}</span>
              <span role="cell" class="ell sm" :class="{ t3: t.status === 'unavailable' }" :title="t.path">{{ t.path ? baseName(t.path) : t.title }}</span>
              <span role="cell" class="st"><span class="led" :class="trackState(t).led"></span>{{ trackState(t).text }}</span>
              <span v-if="t.error" class="xs bad-text why">{{ t.error }}</span>
            </div>
          </div>
        </section>
        <LogView :download-id="id" />
      </template>
      <div v-else class="col g12" aria-busy="true"><span class="sr">Loading</span><span class="sk"></span><span class="sk"></span></div>
    </div>
  </section>
</template>

<style scoped>
.rs .big { font-size: 17px; } .rs .spin-row { padding: 6px 0 4px 4px; justify-content: center; }
.rs .read { align-self: stretch; justify-content: center; gap: 2px; min-width: 140px; } .rs .read .lcd-big { font-size: 32px; } .rs .read .time { margin-top: 10px; font-size: 22px; }
.rs .meta.wide { grid-template-columns: max-content minmax(0, 1fr) max-content minmax(0, 1fr); } .rs .path { word-break: break-all; } .rs .note > .led { margin-top: 4px; }
.rs .trk { grid-template-columns: 22px minmax(0, 1fr) auto; min-height: 38px; padding: 4px 10px; row-gap: 2px; } .rs.compact .row.trk { min-height: 36px; padding-top: 2px; padding-bottom: 2px; }
.rs .why { grid-column: 2 / -1; } .rs .kid { grid-template-columns: 36px minmax(0, 1fr) auto; min-height: 48px; padding: 4px 2px; } .rs.compact .kid { grid-template-columns: 30px minmax(0, 1fr) auto; }
@media (max-width: 340px) { .rs .tb { gap: 6px; } .rs .tb .stripes { display: none; } .rs .tb h1 { margin-right: auto; } }
</style>
