<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, useId, watch } from 'vue'
import { usePhone, vVars } from '../lib/async'

const props = defineProps<{ title?: string; note: string; open?: boolean }>()
const phone = usePhone()
const hover = ref(false), focused = ref(false), nested = ref(false)
const at = ref({ '--x': '0px', '--y': '0px' }), root = ref<HTMLElement>()
const id = useId()
const active = computed(() => !phone.value && !!props.note)
const shown = computed(() => active.value && (hover.value || focused.value || !!props.open))
let timer: ReturnType<typeof setTimeout> | undefined, host: HTMLElement | null = null, setHostDesc = false

function place() {
  const r = root.value?.getBoundingClientRect()
  if (r) at.value = { '--x': `${Math.max(8, Math.min(r.left, window.innerWidth - 328))}px`, '--y': `${r.bottom + 6}px` }
}
const enter = (e: PointerEvent) => { if (active.value && e.pointerType === 'mouse') timer = setTimeout(() => { place(); hover.value = true }, 350) }
const leave = () => { clearTimeout(timer); hover.value = false }
const focusIn = () => { if (active.value) { place(); focused.value = true } }
const focusOut = () => { focused.value = false }
const onKey = (e: KeyboardEvent) => { if (e.key === 'Escape' && (focused.value || hover.value)) { e.preventDefault(); e.stopPropagation(); clearTimeout(timer); focused.value = false; hover.value = false } }

watch(() => props.open, (on) => { if (on && active.value) place() })
watch(shown, (isShown) => {
  if (!host) return
  if (isShown && !host.getAttribute('aria-describedby')) { host.setAttribute('aria-describedby', id); setHostDesc = true }
  else if (!isShown && setHostDesc) { if (host.getAttribute('aria-describedby') === id) host.removeAttribute('aria-describedby'); setHostDesc = false }
})

onMounted(() => {
  host = root.value?.parentElement?.closest<HTMLElement>('button, a[href], input, select, textarea, [tabindex]') ?? null
  nested.value = !!host
  if (host) { host.addEventListener('focus', focusIn); host.addEventListener('blur', focusOut); host.addEventListener('keydown', onKey) }
  if (props.open && active.value) place()
})
onBeforeUnmount(() => {
  clearTimeout(timer)
  if (host) {
    host.removeEventListener('focus', focusIn); host.removeEventListener('blur', focusOut); host.removeEventListener('keydown', onKey)
    if (setHostDesc && host.getAttribute('aria-describedby') === id) host.removeAttribute('aria-describedby')
  }
})
</script>

<template>
  <span ref="root" :class="{ 'has-tip': active }" :tabindex="active && !nested ? 0 : undefined" :aria-describedby="!nested && shown ? id : undefined" @pointerenter="enter" @pointerleave="leave" @focus="focusIn" @blur="focusOut" @keydown="onKey"><span class="tip-t"><slot /></span></span>
  <Teleport v-if="shown" to=".rs"><span :id="id" v-vars="at" class="tipbox at" role="tooltip"><span v-if="title" class="tip-h">{{ title }}</span><span>{{ note }}</span></span></Teleport>
</template>
