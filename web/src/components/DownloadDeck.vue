<script setup lang="ts">
import { computed } from 'vue'
import { RouterLink } from 'vue-router'
import type { Download } from '../api/types'
import { percent, useNow } from '../lib/async'
import { elapsed, originWord } from '../lib/format'
import { useDownloads } from '../stores/downloads'
import { useSources } from '../stores/sources'
import Cover from './Cover.vue'
import Icon from './Icon.vue'
import Lathe from './Lathe.vue'
import Meter from './Meter.vue'

const props = defineProps<{ download: Download; full?: boolean }>()
const downloads = useDownloads(), sources = useSources(), now = useNow()
const d = computed(() => props.download)
const current = computed(() => downloads.currents[d.value.id] ?? '')
const seconds = computed(() => (d.value.started_at ? (now.value - Date.parse(d.value.started_at)) / 1000 : 0))
const two = (n: number) => String(n).padStart(2, '0')
const summary = computed(() => `${d.value.tracks_done} of ${d.value.tracks_total} tracks done`)
const progress = computed(() => percent(d.value) / 100)
</script>

<template>
  <section v-if="full" class="win">
    <div class="tb"><h1>Current download</h1><span class="stripes"></span><span class="led rec blink" title="Downloading"></span></div>
    <div class="full-body">
      <div class="disc"><Lathe :size="170" :progress="progress" :cover="d.cover_url" spin /></div>
      <div class="col g14 facts">
        <div class="two g4">
          <span class="ttl big"><span class="ell">{{ d.title || 'Reading the item' }}</span></span>
          <span class="sub line g12 wrap">{{ d.artist }} <span class="src">{{ sources.name(d.source) }}</span> {{ sources.formatLabel(d.source, d.format) }} · asked by {{ originWord(d.origin, d.origin_user) }}</span>
        </div>
        <div class="lcd tight" role="img" :aria-label="`${summary}, ${elapsed(seconds)} elapsed`">
          <div class="readout"><span class="lcd-big num">{{ two(d.tracks_done) }}/{{ two(d.tracks_total) }}</span><span class="lcd-l">TRACKS DONE</span><span class="lcd-l num time">{{ elapsed(seconds) }} ELAPSED</span></div>
          <div v-if="current" class="lcd-l ell">NOW: {{ current.toUpperCase() }}</div>
        </div>
        <div class="line g12">
          <RouterLink class="key" :to="`/downloads/${d.id}`">Details</RouterLink>
          <button type="button" class="key" @click="downloads.cancel(d.id)"><Icon name="close" />Cancel</button>
        </div>
      </div>
    </div>
  </section>
  <section v-else class="deck" aria-label="Downloading now">
    <div class="deck-top"><span class="led rec blink"></span><h2 class="px">Downloading now</h2><span class="stripes"></span></div>
    <RouterLink class="line g12 plain" :to="`/downloads/${d.id}`">
      <Cover :url="d.cover_url" :size="56" />
      <span class="two grow">
        <span class="ttl"><span class="ell">{{ d.title || 'Reading the item' }}</span></span>
        <span class="sub line g8"><span class="ell">{{ d.artist }}</span><span class="src">{{ sources.name(d.source) }}</span></span>
      </span>
      <Icon name="next" />
    </RouterLink>
    <div class="lcd tight" role="img" :aria-label="`${summary}, ${current ? `now ${current}, ` : ''}${elapsed(seconds)} elapsed`">
      <div class="readout">
        <span class="lcd-big num sm-big">{{ two(d.tracks_done) }}/{{ two(d.tracks_total) }}</span>
        <span class="lcd-l">TRACKS DONE</span>
        <span class="lcd-l num time">{{ elapsed(seconds) }}</span>
      </div>
      <div v-if="current" class="lcd-l ell">NOW: {{ current.toUpperCase() }}</div>
    </div>
    <div v-if="d.tracks_total" class="line g10">
      <span class="px t2 tiny">Tracks</span>
      <Meter class="grow" :done="d.tracks_done" :failed="d.tracks_failed" :total="d.tracks_total" running :label="summary" />
    </div>
    <div class="deck-keys">
      <RouterLink class="key grow" :to="`/downloads/${d.id}`">Details</RouterLink>
      <button type="button" class="key grow" @click="downloads.cancel(d.id)"><Icon name="close" />Cancel</button>
    </div>
  </section>
</template>

<style scoped>
.rs .full-body { display: flex; flex-wrap: wrap; gap: 18px; padding: 16px; }
.rs .disc { padding: 8px 0 8px 8px; }
.rs .facts { flex: 1 1 340px; justify-content: center; }
.rs .big { font-size: 20px; }
.rs .deck-top h2 { font-size: 13px; }
.rs .readout { display: flex; align-items: baseline; gap: 10px; }
.rs .sm-big { font-size: 26px; }
.rs .time { margin-left: auto; }
.rs .tiny { font-size: 11px; }
</style>
