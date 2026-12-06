<script setup lang="ts">
import { usePhone } from '../lib/async'
defineProps<{ name: string; lamp?: string; note?: string; lines: string[]; last?: boolean }>()
const phone = usePhone()
</script>

<template>
  <section :class="phone ? ['smod', { last }] : 'win unit'" :aria-label="name">
    <div :class="phone ? 'col g10' : 'unit-body'">
      <div :class="phone ? 'smod-h' : 'plate'">
        <template v-if="phone"><span v-if="lamp" class="led" :class="lamp"></span><h2>{{ name }}</h2><span v-if="note" class="sub">{{ note }}</span></template>
        <template v-else><h2><span v-if="lamp" class="led" :class="lamp"></span>{{ name }}</h2><span v-if="note" class="sub">{{ note }}</span></template>
      </div>
      <div v-if="lines.length" class="lcd" :class="{ facts: !phone }"><div v-for="l in lines" :key="l" class="lcd-l">{{ l }}</div></div>
      <slot name="text" />
      <div v-if="$slots.keys" :class="phone ? 'smod-keys' : 'line g12'"><slot name="keys" /></div>
      <slot />
    </div>
  </section>
</template>

<style scoped>
.rs .facts { flex: 1 1 220px; max-width: 340px; min-height: 72px; justify-content: center; }
.rs .smod.last { border-bottom: 0; }
</style>
