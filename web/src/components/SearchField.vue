<script setup lang="ts">
import { ref } from 'vue'
import { usePhone } from '../lib/async'
import Icon from './Icon.vue'

defineProps<{ modelValue: string; label: string; placeholder: string; disabled?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [string]; submit: []; clear: [] }>()
const phone = usePhone(), inputEl = ref<HTMLInputElement>()
let composing = false

const onInput = (e: Event) => { if (!composing && !(e as InputEvent).isComposing) emit('update:modelValue', (e.target as HTMLInputElement).value) }
const onCompEnd = (e: CompositionEvent) => { composing = false; emit('update:modelValue', (e.target as HTMLInputElement).value) }
const onEnter = (e: KeyboardEvent) => { if (!composing && !e.isComposing && e.keyCode !== 229) { e.preventDefault(); emit('submit') } }
const clear = () => { emit('update:modelValue', ''); emit('clear'); inputEl.value?.focus() }
defineExpose({ focus: () => inputEl.value?.focus() })
</script>

<template>
  <div class="line g10 search-bar">
    <label class="field grow">
      <Icon name="search" /><span class="sr">{{ label }}</span>
      <input ref="inputEl" type="search" :value="modelValue" :disabled="disabled" :placeholder="placeholder" enterkeyhint="search" @compositionstart="composing = true" @compositionend="onCompEnd" @input="onInput" @keydown.enter="onEnter" />
      <kbd v-if="!phone && !modelValue" class="px slash">/</kbd>
      <button v-if="modelValue" type="button" class="key flat icon" aria-label="Clear" @click="clear"><Icon name="close" /></button>
    </label>
    <slot name="after" />
  </div>
</template>

<style scoped>
@media (max-width: 719px) { .rs .search-bar > .field { flex: 1 1 0; } }
</style>
