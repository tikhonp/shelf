<script setup lang="ts">
import Modal from './Modal.vue'

defineProps<{ url: string; label: string }>()
defineEmits<{ close: [] }>()
</script>

<template>
  <Modal :title="label" :label="label" close-label="Close artwork preview" max-width="min(92vw, 720px)" dismiss-on-backdrop fit @close="$emit('close')">
    <div class="ib-cover-stage"><img :src="url" :alt="label" /></div>
  </Modal>
</template>

<style scoped>
.rs .ib-cover-stage { display: flex; align-items: center; justify-content: center; min-width: 240px; min-height: 240px; padding: 16px; background: var(--field); }
.rs .ib-cover-stage img { display: block; max-width: min(85vw, 640px); max-height: calc(92dvh - 80px); width: auto; height: auto; object-fit: contain; }
</style>
