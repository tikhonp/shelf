<script setup lang="ts">
import { computed, ref } from 'vue'
import { RouterLink } from 'vue-router'
import type { Format, Item } from '../api/types'
import { defaultFormat, releaseFormats, topFrequency } from '../lib/formats'
import { kindWord } from '../lib/format'
import { percent, stateText, usePhone } from '../lib/async'
import { useDownloads } from '../stores/downloads'
import { useSources } from '../stores/sources'
import FormatKnob from './FormatKnob.vue'
import FormatMenu from './FormatMenu.vue'
import Icon from './Icon.vue'

const props = defineProps<{ item: Item }>()
const phone = usePhone(), sources = useSources(), downloads = useDownloads()
const source = computed(() => props.item.ref.source)
const formats = computed(() => releaseFormats(sources.formats(source.value), props.item.ref.kind, props.item.quality))
const picked = ref(''), menu = ref(false), busy = ref(false)
const chosen = computed({
  get: () => (formats.value.find((f) => f.id === picked.value) ?? defaultFormat(formats.value))?.id ?? '',
  set: (id: string) => { picked.value = id },
})
const format = computed(() => formats.value.find((f) => f.id === chosen.value))
const live = computed(() => downloads.liveStatus(props.item.ref, props.item.status))
const statusLine = computed(() => stateText(live.value))
const active = computed(() => live.value?.state === 'queued' || live.value?.state === 'running')
const inLibrary = computed(() => live.value?.state === 'in_library')
const action = computed(() => (inLibrary.value ? 'Fetch missing' : `Download ${kindWord(props.item.ref.kind).toLowerCase()}`))
const top = computed(() => topFrequency(format.value, props.item.quality.sample_rate))
const xOf = (hz: number) => 81.5 * Math.log10(hz / 20)
const eqEdge = computed(() => Math.min(296, xOf(top.value ?? 20000)))
const eqLimit = xOf(20000)

async function go() {
  busy.value = true
  await downloads.queue(props.item.ref, { format: chosen.value || undefined, force: inLibrary.value, title: props.item.title, cover: props.item.cover_url })
  busy.value = false
}
const pick = (f: Format) => { chosen.value = f.id; menu.value = false }
</script>

<template>
  <div class="col g8">
    <span v-if="statusLine" class="st"><span class="led" :class="statusLine.led"></span>{{ statusLine.text }}</span>
    <RouterLink v-if="active" class="key block" :class="{ lg: phone }" :to="`/downloads/${live?.download_id}`">
      {{ live?.state === 'running' ? `Downloading ${percent(live)}%` : 'Queued' }}
    </RouterLink>
    <template v-else-if="phone">
      <div class="menu-at">
        <div class="split block">
          <button type="button" class="key sun lg" :disabled="busy" @click="go"><Icon name="download" />{{ action }}</button>
          <button type="button" class="key sun lg icon" aria-label="Choose format" aria-haspopup="menu" :aria-expanded="menu" @click="menu = !menu"><Icon name="chevron" /></button>
        </div>
        <FormatMenu v-if="menu" :formats="formats" :source="sources.name(source)" :chosen="chosen" @pick="pick" @close="menu = false" />
      </div>
      <p class="t3 sm center">Format: {{ format?.label }}<template v-if="item.ref.kind === 'playlist'">. Tracks below this format download at their highest available quality.</template></p>
    </template>
    <template v-else>
      <button type="button" class="key sun start" :disabled="busy" @click="go"><Icon name="download" />{{ action }} · {{ format?.label }}</button>
      <div v-if="formats.length" class="panel line g14 wrap">
        <FormatKnob v-model="chosen" :formats="formats" />
        <div v-if="item.ref.kind === 'album' && top" class="eq" role="img" :aria-label="`${format?.label}, reaches ${(top / 1000).toFixed(1)} kHz`">
          <svg viewBox="0 0 300 100" aria-hidden="true">
            <path class="grid" d="M0 30 H300 M0 60 H300 M57 0 V100 M138 0 V100 M220 0 V100" />
            <path class="fill" :d="`M0 30 H${eqEdge} L${eqEdge + 3} 90 L0 90 Z`" />
            <path class="curve" :d="`M0 30 H${eqEdge} L${eqEdge + 3} 90`" />
            <line class="limit" :x1="eqLimit" y1="6" :x2="eqLimit" y2="94" />
            <text x="4" y="96">20 Hz</text><text x="122" y="96">1 kHz</text><text x="214" y="16">20 kHz</text>
          </svg>
        </div>
        <p v-else class="t2 sm about">{{ format?.description }}</p>
      </div>
    </template>
  </div>
</template>

<style scoped>
.rs .menu-at { position: relative; }
.rs .start { align-self: flex-start; }
.rs .about { flex: 1 1 150px; }
.rs .eq { flex: 1 1 150px; position: relative; overflow: hidden; background: var(--lcd); border: 1px solid var(--ink); border-radius: 5px; box-shadow: inset 1px 2px 6px rgba(0, 0, 0, .85); }
.rs .eq svg { display: block; width: 100%; height: auto; }
.rs .eq .grid { stroke: color-mix(in srgb, var(--lcd-text) 22%, transparent); stroke-width: 1; fill: none; }
.rs .eq .limit { stroke: color-mix(in srgb, var(--sun) 75%, var(--lcd-text)); stroke-width: 1.2; stroke-dasharray: 3 3; fill: none; }
.rs .eq .curve { stroke: var(--lcd-text); stroke-width: 2.2; fill: none; filter: drop-shadow(0 0 3px var(--lcd-glow)); }
.rs .eq .fill { fill: color-mix(in srgb, var(--lcd-text) 16%, transparent); stroke: none; }
.rs .eq text { fill: color-mix(in srgb, var(--lcd-text) 85%, transparent); font: 11px var(--disp); }
</style>
