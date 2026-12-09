<script setup lang="ts">
import { nextTick, ref } from 'vue'
import GenreInput from './GenreInput.vue'
import Icon from './Icon.vue'

const props = defineProps<{ values: string[]; label: string; long?: boolean; genre?: boolean; disabled?: boolean }>()
const emit = defineEmits<{ update: [values: string[]] }>()
const root = ref<HTMLElement>()

const change = (i: number, v: string) => emit('update', props.values.map((x, j) => (j === i ? v : x)))
function remove(i: number) {
  emit('update', props.values.filter((_, j) => j !== i))
  void nextTick(() => {
    const inputs = root.value?.querySelectorAll<HTMLElement>('input, textarea')
    if (inputs?.length) inputs[Math.min(i, inputs.length - 1)]?.focus()
    else root.value?.querySelector<HTMLElement>('.lf-add')?.focus()
  })
}
function add() {
  const idx = props.values.length
  emit('update', [...props.values, ''])
  void nextTick(() => {
    const inputs = root.value?.querySelectorAll<HTMLElement>('input, textarea')
    ;(inputs?.[idx] ?? inputs?.[inputs.length - 1])?.focus()
  })
}
</script>

<template>
  <div ref="root" class="col g4" role="group" :aria-label="label">
    <template v-for="(v, i) in values" :key="i">
      <GenreInput v-if="genre && !long" :model-value="v" input-class="lib-in" :disabled="disabled" :aria-label="`${label}, value ${i + 1}`" :exclude="values.filter((_, j) => j !== i)" @update:model-value="change(i, $event)">
        <template v-if="!disabled" #after>
          <button type="button" class="key sm icon" :aria-label="`Remove ${label} value ${i + 1}`" title="Remove value" @click="remove(i)"><Icon name="close" /></button>
        </template>
      </GenreInput>
      <div v-else class="line g8">
        <textarea v-if="long" class="ib-text grow" rows="5" :value="v" :disabled="disabled" :aria-label="`${label}, value ${i + 1}`" @input="change(i, ($event.target as HTMLTextAreaElement).value)"></textarea>
        <input v-else class="lib-in grow" :value="v" :disabled="disabled" :aria-label="`${label}, value ${i + 1}`" @input="change(i, ($event.target as HTMLInputElement).value)" />
        <button v-if="!disabled" type="button" class="key sm icon" :aria-label="`Remove ${label} value ${i + 1}`" title="Remove value" @click="remove(i)"><Icon name="close" /></button>
      </div>
    </template>
    <p v-if="!values.length" class="t2 sm">No values: the tag is removed.</p>
    <button v-if="!disabled" type="button" class="lf-add" @click="add"><Icon name="plus" size="s" />Add value</button>
  </div>
</template>
