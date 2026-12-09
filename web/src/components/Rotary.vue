<script setup lang="ts" generic="T extends string">
import { computed, ref } from 'vue'
import { typeAngles } from '../lib/formats'
import { usePhone } from '../lib/async'
import Knob from './Knob.vue'

const props = defineProps<{
  color: 'red' | 'grey'
  options: { id: T; label: string }[]
  modelValue: T
  label: string
  knobVerb: string
}>()
const emit = defineEmits<{ 'update:modelValue': [T] }>()
const phone = usePhone()
const root = ref<HTMLElement>()

const at = computed(() => props.options.findIndex((o) => o.id === props.modelValue))
const activeIdx = computed(() => Math.max(0, at.value))
const turn = () => emit('update:modelValue', props.options[(activeIdx.value + 1) % props.options.length]!.id)

function onKey(e: KeyboardEvent, i: number) {
  if (e.shiftKey || e.ctrlKey || e.metaKey || e.altKey) return
  const n = props.options.length
  const next = { ArrowRight: (i + 1) % n, ArrowDown: (i + 1) % n, ArrowLeft: (i + n - 1) % n, ArrowUp: (i + n - 1) % n, Home: 0, End: n - 1 }[e.key]
  if (next === undefined) return
  e.preventDefault()
  e.stopPropagation()
  const target = props.options[next]!
  emit('update:modelValue', target.id)
  root.value?.querySelector<HTMLElement>(`[role="radio"][data-opt="${target.id}"]`)?.focus()
}
</script>

<template>
  <div ref="root" class="rotary" role="radiogroup" :aria-label="label">
    <div class="rot-labels">
      <button v-for="(o, i) in options.slice(0, 2)" :key="o.id" type="button" role="radio" :data-opt="o.id" :aria-checked="o.id === modelValue" :tabindex="i === activeIdx ? 0 : -1" @click="emit('update:modelValue', o.id)" @keydown="onKey($event, i)">
        <span class="led"></span>{{ o.label }}
      </button>
      <Knob :color="color" :size="phone || color === 'red' ? 48 : 44" :angle="typeAngles[activeIdx] ?? 0" :label="`${knobVerb}, now ${options[activeIdx]?.label}`" @press="turn" />
      <button v-for="(o, i) in options.slice(2)" :key="o.id" type="button" role="radio" :data-opt="o.id" :aria-checked="o.id === modelValue" :tabindex="i + 2 === activeIdx ? 0 : -1" @click="emit('update:modelValue', o.id)" @keydown="onKey($event, i + 2)">
        <span class="led"></span>{{ o.label }}
      </button>
    </div>
  </div>
</template>
