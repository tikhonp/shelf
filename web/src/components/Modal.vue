<script setup lang="ts">
import { ref, useId } from 'vue'
import { useFocusTrap, vVars } from '../lib/async'
import Icon from './Icon.vue'

const props = withDefaults(defineProps<{
  title?: string; titleId?: string; label?: string; role?: 'dialog' | 'alertdialog'; led?: string
  closable?: boolean; closeLabel?: string; maxWidth?: string; describedby?: string; dismissOnBackdrop?: boolean; fit?: boolean
}>(), { role: 'dialog', closable: true, closeLabel: 'Close', maxWidth: '520px', dismissOnBackdrop: false, fit: false })

const emit = defineEmits<{ close: [] }>(), dialog = ref<HTMLElement>(), closeBtn = ref<HTMLButtonElement>(), tid = props.titleId ?? useId()
useFocusTrap(dialog, () => emit('close'), { fallback: closeBtn, initialSelector: props.role === 'alertdialog' ? '.ask-keys .key:not(.sun)' : undefined })
</script>

<template>
  <div class="scrim" @click.self="dismissOnBackdrop && emit('close')">
    <section ref="dialog" v-vars="{ '--mw': maxWidth }" class="win dlg modal-box" :class="{ fit }" :role="role" aria-modal="true" :aria-labelledby="!label && title ? tid : undefined" :aria-label="label || undefined" :aria-describedby="describedby">
      <div class="tb">
        <span v-if="led" class="led" :class="led"></span>
        <h2 v-if="title" :id="tid" class="ell">{{ title }}</h2>
        <span class="stripes"></span>
        <slot name="caps" />
        <button v-if="closable" ref="closeBtn" type="button" class="wbtn" :aria-label="closeLabel" @click="emit('close')"><Icon name="close" /></button>
      </div>
      <slot />
    </section>
  </div>
</template>

<style scoped>
.rs .modal-box { max-width: var(--mw); } .rs .modal-box.fit { width: auto; }
</style>
