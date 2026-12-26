<script setup lang="ts">
import { computed, ref } from 'vue'

const props = defineProps<{ modelValue?: string | number | boolean }>()
const emit = defineEmits<{ 'update:modelValue': [value: string] }>()
const editing = ref(false)
const original = computed(() => String(props.modelValue ?? ''))

// Textareas expose every line ending as LF. Keep the original breaks on either side of an edit.
function restoreBreaks(value: string) {
  if (!original.value.includes('\r')) return value
  let endings: string[] = original.value.match(/\r\n?|\n/g)!
  const lines = value.split('\n'), added = lines.length - 1 - endings.length
  if (added) {
    const before = original.value.split(/\r\n?|\n/)
    let at = 0
    while (at < endings.length && at < lines.length - 1 && before[at] === lines[at]) at++
    if (added < 0) endings.splice(at, -added)
    else endings = endings.slice(0, at).concat(Array<string>(added).fill(endings[0]!), endings.slice(at))
  }
  let i = 0
  return value.replace(/\n/g, (_, offset) => {
    const ending = endings[i++]!
    // Two newly adjacent breaks must not collapse into one CRLF.
    return ending === '\r' && value[offset + 1] === '\n' && endings[i] === '\n' ? '\r\n' : ending
  })
}
const text = computed({
  get: () => original.value.replace(/\r\n?/g, '\n'),
  set: (value: string) => emit('update:modelValue', restoreBreaks(value)),
})
</script>
<template>
  <textarea v-if="editing || text.includes('\n')" v-model="text" rows="2" @focus="editing = true" @blur="editing = false"></textarea>
  <input v-else v-model="text" />
</template>
