<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import type { LibraryTrack } from '../api/types'
import { duration } from '../lib/format'
import { usePhone } from '../lib/async'
import { useAuth } from '../stores/auth'
import { useEditor } from '../stores/editor'
import { usePlayer } from '../stores/player'
import Icon from './Icon.vue'

const props = withDefaults(defineProps<{ part?: 'tracks' | 'player' | 'both' }>(), { part: 'tracks' })
const phone = usePhone(), editor = useEditor(), player = usePlayer()
const audio = ref<HTMLAudioElement>(), time = ref(0), length = ref(0), transcoded = ref(false)

const total = computed(() => editor.tracks.reduce((n, t) => n + t.duration, 0))
const isPlaying = (t: LibraryTrack) => player.track?.id === t.id && player.playing
const src = computed(() => (player.track ? `/api/library/tracks/${player.track.id}/audio${transcoded.value ? '?transcode=1' : ''}` : ''))
const two = (n: number) => String(n).padStart(2, '0')
const title = computed(() => (player.track ? `${two(player.track.track)} ${player.track.title}`.toUpperCase() : ''))
const shownLength = computed(() => (Number.isFinite(length.value) && length.value) || player.track?.duration || 0)
const words = computed(() => `Playing track ${two(player.track?.track ?? 0)}, ${player.track?.title}, ${duration(time.value)} of ${duration(shownLength.value)}`)

if (props.part !== 'tracks') {
  watch(() => [player.playing, src.value, audio.value] as const, ([playing, , el]) => {
    if (!el) return
    if (playing) el.play()?.catch(() => {}); else el.pause()
  }, { flush: 'post' })
  watch(() => player.track?.id, () => (transcoded.value = false))
  watch(src, () => { time.value = 0; length.value = 0 })
  onBeforeUnmount(() => player.stop())
}

const skip = (by: number) => { if (!audio.value) return false; audio.value.currentTime = Math.max(0, audio.value.currentTime + by); return true }
const seek = (e: Event) => { if (audio.value) audio.value.currentTime = Number((e.target as HTMLInputElement).value) }
async function failed() {
  try { await useAuth().check(); if (useAuth().locked) return } catch { return }
  if (!transcoded.value) { transcoded.value = true; return }
  player.playing = false; player.error = "This browser can't play this file."
}
defineExpose({ skip })
</script>

<template>
  <div v-if="part !== 'player'" class="lib-tracks rows" role="grid" aria-label="Tracks">
    <div class="row g-lt all" :class="{ cur: editor.trackId === null }" role="row">
      <span></span><span></span>
      <button type="button" class="lib-open ttl" @click="editor.trackId = null"><span class="ell">All {{ editor.tracks.length }} tracks</span></button>
      <span class="t2 num sm r">{{ duration(total) }}</span>
    </div>
    <div v-for="t in editor.tracks" :key="t.id" class="row g-lt" :class="{ cur: editor.trackId === t.id }" role="row">
      <button type="button" class="key flat icon" :class="{ sm: !phone }" :disabled="!!t.error" :aria-label="`${isPlaying(t) ? 'Pause' : 'Play'} ${t.title}`" @click="player.toggle(t)"><Icon :name="isPlaying(t) ? 'pause' : 'play'" /></button>
      <span class="t3 num sm r">{{ t.track || '' }}</span>
      <button type="button" class="lib-open ttl" :disabled="!!t.error" @click="editor.trackId = t.id"><span class="ell">{{ t.title || t.path.split('/').pop() }}</span></button>
      <span class="t2 num sm r">{{ duration(t.duration) }}</span>
      <span v-if="editor.stage[t.id]" class="led stg" role="img" aria-label="Staged"></span>
      <span v-else-if="t.error" class="led bad" role="img" :aria-label="t.error" :title="t.error"></span>
      <span v-else-if="t.issues.some((i) => !i.kind.startsWith('guide_'))" class="led iss" role="img" aria-label="Has issues"></span>
    </div>
  </div>
  <div v-if="part !== 'tracks' && player.track" class="lib-player" role="group" aria-label="Player">
    <audio ref="audio" :src="src" preload="metadata" @timeupdate="time = audio?.currentTime ?? 0" @loadedmetadata="length = audio?.duration ?? 0" @durationchange="length = audio?.duration ?? 0" @ended="player.playing = false" @error="failed"></audio>
    <div class="lcd" role="img" :aria-label="words">
      <div class="lcd-l line g10"><span class="ell">{{ player.error ? player.error.toUpperCase() : title }}</span><span class="num end">{{ duration(time) }}/{{ duration(shownLength) }}</span></div>
    </div>
    <div class="lib-player-keys">
      <button type="button" class="key sm icon" :aria-label="player.playing ? 'Pause' : 'Play'" @click="player.toggle(player.track)"><Icon :name="player.playing ? 'pause' : 'play'" /></button>
      <input class="lib-scrub" type="range" min="0" :max="Math.ceil(shownLength)" :value="time" aria-label="Position in the track" @input="seek" />
      <button type="button" class="key sm icon" aria-label="Close the player" @click="player.stop()"><Icon name="close" /></button>
    </div>
  </div>
</template>

<style scoped>
.rs .end { margin-left: auto; flex: none; }
</style>
