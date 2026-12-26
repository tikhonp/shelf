<script setup lang="ts">
import { useRoute, useRouter } from 'vue-router'
import { useLibrary } from '../stores/library'

const route = useRoute(), router = useRouter(), library = useLibrary()
</script>

<template>
  <div class="segk library-tabs" role="group" aria-label="Library view">
    <button type="button" :aria-pressed="!route.path.startsWith('/library/playlists')" @click="router.push({ name: 'library', query: library.appliedQuery ? { q: library.appliedQuery } : {} })">Albums</button>
    <button type="button" :aria-pressed="route.path.startsWith('/library/playlists')" @click="router.push('/library/playlists')">Playlists</button>
  </div>
</template>

<style scoped>
.rs .library-tabs { display: flex; margin: 12px 14px 0; align-self: stretch; }
.rs .library-tabs button { flex: 1; min-width: 0; padding: 0 6px; }
</style>
