<script setup lang="ts">
import { onMounted, watch } from 'vue'
import { RouterView } from 'vue-router'
import { setAuthHandling } from './api/client'
import AccountAuth from './components/AccountAuth.vue'
import Shell from './components/Shell.vue'
import { useAuth } from './stores/auth'
import { useEvents } from './stores/events'
import { usePlayer } from './stores/player'

const auth = useAuth()
setAuthHandling(auth.expired, () => auth.locked)
onMounted(() => void auth.check().catch(() => {}))
watch(() => auth.locked, (locked) => {
  if (locked) { useEvents().disconnect(); usePlayer().stop() }
  else if (auth.mounted) useEvents().connect()
})
</script>

<template>
  <AccountAuth v-if="!auth.mounted" mode="desk" />
  <div v-if="auth.mounted" :inert="auth.locked || undefined" :aria-hidden="auth.locked || undefined">
    <Shell><RouterView /></Shell>
  </div>
  <AccountAuth v-if="auth.locked && auth.mounted" mode="dialog" />
</template>
