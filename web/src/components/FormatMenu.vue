<script setup lang="ts">
import { computed, ref } from 'vue'
import type { Format } from '../api/types'
import { usePopup } from '../lib/async'
import { menuFormats } from '../lib/formats'
import Icon from './Icon.vue'

const props = defineProps<{ formats: Format[]; source: string; chosen?: string }>()
const emit = defineEmits<{ pick: [Format]; close: [] }>()
const list = computed(() => menuFormats(props.formats)), current = computed(() => props.chosen ?? list.value[0]?.id)
const root = ref<HTMLElement>()
usePopup(ref(true), (t) => !!root.value?.parentElement?.contains(t), (byEsc) => { if (byEsc) root.value?.parentElement?.querySelector<HTMLElement>('[aria-haspopup="menu"]')?.focus(); emit('close') }, () => root.value?.querySelector('button')?.focus())
</script>

<template>
  <div ref="root" class="pop" role="menu" :aria-label="`${source} format`">
    <div class="pop-h">{{ source }} format</div>
    <button v-for="f in list" :key="f.id" type="button" role="menuitemradio" :aria-checked="f.id === current" :class="{ hl: f.id === current }" @click="emit('pick', f)">
      <span class="ck"><Icon v-if="f.id === current" name="check" /></span>
      <span class="two"><span class="bold">{{ f.label }}</span><span class="about">{{ f.description }}</span></span>
      <span class="hint">{{ f.default ? 'Default' : '' }}</span>
    </button>
  </div>
</template>

<style scoped>
.rs .pop { top: calc(100% + 6px); right: 0; }
.rs .about { font-size: 13px; opacity: .85; }
@media (max-width: 719px) { .rs .pop { left: 0; right: 0; } }
</style>
