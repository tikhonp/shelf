<script setup lang="ts" generic="T extends string | number">
import { computed, nextTick, ref } from 'vue'
import { usePopup } from '../lib/async'
import Icon from './Icon.vue'

const props = defineProps<{ label: string; options: { id: T; label: string }[]; value: T }>()
const emit = defineEmits<{ pick: [id: T] }>()
const open = ref(false), active = ref(0), root = ref<HTMLElement>(), trigger = ref<HTMLButtonElement>()
const current = computed(() => props.options.find((o) => o.id === props.value)?.label ?? props.label)

function focusItem(i: number) {
  const btns = root.value?.querySelectorAll<HTMLElement>('.pop [role="menuitemradio"]')
  if (!btns?.length) return
  active.value = Math.max(0, Math.min(i, btns.length - 1)); btns[active.value]?.focus()
}
function openMenu(where: 'selected' | 'first' | 'last' = 'selected') {
  const n = props.options.length; if (!n) return
  active.value = where === 'last' ? n - 1 : where === 'first' ? 0 : Math.max(0, props.options.findIndex((o) => o.id === props.value))
  open.value = true
}
const closeMenu = (restore = false) => { open.value = false; if (restore) void nextTick(() => trigger.value?.focus()) }
const toggle = () => (open.value ? closeMenu(true) : openMenu('selected'))
const pick = (id: T) => { emit('pick', id); closeMenu(true) }
const triggerKey = (e: KeyboardEvent) => { if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); openMenu(e.key === 'ArrowUp' ? 'last' : 'selected') } }
function menuKey(e: KeyboardEvent, i: number) {
  const n = props.options.length; if (!n) return
  if (e.key === 'Tab') { closeMenu(false); return }
  const next = { ArrowDown: (i + 1) % n, ArrowUp: (i + n - 1) % n, Home: 0, End: n - 1 }[e.key]
  if (next !== undefined) { e.preventDefault(); focusItem(next) }
}
usePopup(open, (t) => !!root.value?.contains(t), (esc) => closeMenu(esc), () => focusItem(active.value))
</script>

<template>
  <span ref="root" class="pick">
    <button ref="trigger" type="button" class="wbtn txt pick-cap" aria-haspopup="menu" :aria-expanded="open" :aria-label="`${label}: ${current}`" @click="toggle" @keydown="triggerKey"><span class="ell">{{ current }}</span><Icon name="chevron" /></button>
    <div v-if="open" class="pop" role="menu" :aria-label="label">
      <button v-for="(o, i) in options" :key="o.id" type="button" role="menuitemradio" :aria-checked="o.id === value" :tabindex="i === active ? 0 : -1" :class="{ hl: o.id === value }" @click="pick(o.id)" @keydown="menuKey($event, i)">
        <span class="ck"><Icon v-if="o.id === value" name="check" /></span><span class="ell">{{ o.label }}</span>
      </button>
    </div>
  </span>
</template>

<style scoped>
.rs .pick { position: relative; display: inline-flex; min-width: 0; }
.rs .pick-cap { max-width: 220px; height: 32px; }
.rs .pop { top: calc(100% + 6px); left: 0; max-height: min(420px, calc(100dvh - 200px)); overflow-y: auto; }
@media (max-width: 719px) { .rs .pick-cap { height: 40px; } }
</style>
