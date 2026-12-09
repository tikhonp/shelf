<script setup lang="ts">
import { useId } from 'vue'
import { RouterLink } from 'vue-router'
import { usePhone } from '../lib/async'
import Icon from './Icon.vue'

defineProps<{ title: string; error: string; busy?: boolean; backTo?: string; winClass?: string }>()
defineEmits<{ retry: [] }>()
const phone = usePhone()
const id = useId()
</script>

<template>
  <div :class="phone ? 'stack' : 'page'">
    <section class="win detect-err" :class="winClass" :aria-labelledby="id">
      <div class="tb">
        <RouterLink v-if="phone && backTo" class="wbtn" :to="backTo" aria-label="Back to the library" title="Library"><Icon name="back" /></RouterLink>
        <h1 :id="id">{{ title }}</h1>
        <span class="stripes"></span>
      </div>
      <div class="pad col g8" role="alert">
        <p class="bad-text">{{ error }}</p>
        <div class="line g8"><button type="button" class="key sm" :disabled="busy" @click="$emit('retry')">Retry</button></div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.rs .page > .detect-err { flex: 1; align-self: flex-start; max-width: 640px; }
</style>
