<script setup lang="ts">
import { computed, ref } from 'vue'
import { RouterLink } from 'vue-router'
import type { Format, ItemStatus, Quality, Ref } from '../api/types'
import { defaultFormat, releaseFormats } from '../lib/formats'
import { percent } from '../lib/async'
import { useDownloads } from '../stores/downloads'
import { useSources } from '../stores/sources'
import FormatMenu from './FormatMenu.vue'
import Icon from './Icon.vue'

const props = defineProps<{ itemRef: Ref; title: string; quality?: Quality; status?: ItemStatus; cover?: string; layout: 'phone' | 'wide' | 'narrow' | 'track' }>()
const downloads = useDownloads(), sources = useSources(), menu = ref(false), busy = ref(false)
const live = computed(() => downloads.liveStatus(props.itemRef, props.status))
const formats = computed(() => releaseFormats(sources.formats(props.itemRef.source), props.itemRef.kind, props.quality))
const fallback = computed(() => defaultFormat(formats.value))
const iconClass = computed(() => (props.layout === 'phone' ? 'big' : props.layout === 'track' ? 'sm flat' : 'sm'))

async function go(format?: Format) {
  menu.value = false; busy.value = true
  await downloads.queue(props.itemRef, { format: (format ?? fallback.value)?.id, title: props.title, cover: props.cover })
  busy.value = false
}
</script>

<template>
  <span v-if="live?.state === 'in_library'" class="mark" :class="{ big: layout === 'phone' }" role="img" aria-label="In library"><Icon name="check" size="l" /></span>
  <RouterLink v-else-if="live?.state === 'running'" class="key icon px" :class="iconClass" :to="`/downloads/${live.download_id}`" :aria-label="`Downloading, ${percent(live)} percent. Open the download`">{{ percent(live) }}%</RouterLink>
  <RouterLink v-else-if="live?.state === 'queued'" class="key icon" :class="iconClass" :to="`/downloads/${live.download_id}`" aria-label="Queued. Open the download"><Icon name="clock" /></RouterLink>
  <button v-else-if="layout === 'phone'" type="button" class="key sun icon big" :disabled="busy" :aria-label="`Download ${title} in ${fallback?.label ?? ''}`" :title="`Download ${title} in ${fallback?.label ?? ''}`" @click="go()">
    <Icon :name="live ? 'retry' : 'download'" size="l" />
  </button>
  <span v-else-if="layout === 'wide'" class="split block">
    <button type="button" class="key sm" :disabled="busy" :aria-label="`Download ${title}`" @click="go()"><Icon name="download" size="s" />{{ live ? 'Retry' : 'Download' }}</button>
    <button type="button" class="key sm" aria-label="Choose format" aria-haspopup="menu" :aria-expanded="menu" @click="menu = !menu"><Icon name="chevron" size="s" /></button>
    <FormatMenu v-if="menu" :formats="formats" :source="sources.name(itemRef.source)" @pick="go" @close="menu = false" />
  </span>
  <button v-else type="button" class="key icon" :class="iconClass" :disabled="busy" :aria-label="`Download ${title}`" :title="`Download ${title}`" @click="go()"><Icon :name="live ? 'retry' : 'download'" size="s" /></button>
</template>

<style scoped>
.rs .key.big, .rs .mark.big { width: 50px; height: 50px; }
.rs .mark { display: inline-flex; align-items: center; justify-content: center; width: 32px; height: 32px; color: var(--text-2); }
@media (max-width: 719px) { .rs .key.sm.icon { width: 44px; height: 44px; } }
</style>
