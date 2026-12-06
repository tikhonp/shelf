<script setup lang="ts">
import { computed } from 'vue'
import { RouterLink } from 'vue-router'
import { count } from '../lib/format'
import { useDownloads } from '../stores/downloads'
import { useEditor } from '../stores/editor'
import { useStatus } from '../stores/status'
import Icon from './Icon.vue'

const downloads = useDownloads(), editor = useEditor(), status = useStatus()
const out = computed(() => editor.outcome)
const reason = computed(() => out.value?.reason ?? '')
const deleting = computed(() => !!out.value?.deleting)
const big = computed(() => ({ conflict: deleting.value ? 'FOLDER CHANGED' : 'FILES CHANGED', locked: 'LOCKED', busy: 'BUSY', partial: 'PARTLY DELETED' })[reason.value] ?? (deleting.value ? 'DELETE FAILED' : 'SAVE FAILED'))
const small = computed(() => ({ conflict: 'SINCE YOU OPENED', locked: 'OWNED BY ANOTHER USER', busy: 'A DOWNLOAD IS RUNNING', partial: 'SEE BELOW' })[reason.value] ?? 'SEE BELOW')

const delWords: Record<string, string> = {
  conflict: 'The folder changed or went away after the album opened, so Shelf deleted nothing.',
  locked: "Shelf can't delete files or folders that belong to another user or group, so it deleted nothing. Match the folder's UID and GID to Shelf's user (10001:10001 by default in Docker), then press Delete again.",
  busy: 'A download is writing into this folder, so Shelf deleted nothing. Press Delete again when it ends.',
  partial: 'Shelf deleted some of the folder and stopped at a file it could not remove. Press Delete again for the rest.',
}
const saveWords: Record<string, string> = {
  conflict: 'Another tool changed these files after the album opened. Shelf wrote nothing. Reload reads the files again and keeps your staged changes.',
  locked: "Shelf can't write files that belong to another user or group, so it wrote nothing. Your staged changes stay. Match the folder's UID and GID to Shelf's user (10001:10001 by default in Docker), then press Save again.",
  busy: 'A download is writing into this folder. Your staged changes stay. Press Save again when it ends.',
}
const words = computed(() => (deleting.value ? (delWords[reason.value] ?? 'Shelf deleted nothing.') : (saveWords[reason.value] ?? 'Your staged changes stay.')))
const saved = computed(() => {
  const o = out.value; if (!o?.ok) return ''
  const what = o.changes > 0 ? `${count(o.changes, 'change')} on ${count(o.tracks, 'track')}.` : 'Cover saved.'
  return status.scan?.enabled ? `${what} Navidrome is scanning.` : what
})
</script>

<template>
  <div v-if="editor.saving || editor.deleting" class="lib-save" role="status">
    <div class="lcd row-lcd"><span class="led run blink"></span><span class="lcd-l">{{ editor.saving ? `SAVING ${editor.readable.length} FILES` : `DELETING ${editor.deleting?.deleted?.files ?? 0} FILES` }}</span></div>
  </div>
  <div v-else-if="out && !out.ok" class="not-saved" role="alert">
    <div class="tb"><span class="led" :class="['conflict', 'locked', 'busy'].includes(reason) ? 'warn' : 'bad'"></span><h3>{{ deleting ? (reason === 'partial' ? 'Partly deleted' : 'Not deleted') : 'Not saved' }}</h3><span class="stripes"></span><button type="button" class="wbtn" aria-label="Close" @click="editor.outcome = null"><Icon name="close" /></button></div>
    <div class="col g12 pad">
      <div class="lcd lcd-state ns-lcd"><div class="lcd-big">{{ big }}</div><div class="lcd-l">{{ small }}</div></div>
      <div v-if="!['conflict', 'locked', 'busy'].includes(reason) && out.message" class="term">{{ out.message }}</div>
      <p v-else-if="out.message && reason !== 'conflict'" class="t2 sm">{{ out.message }}</p>
      <p class="t2">{{ words }}</p>
      <RouterLink v-if="reason === 'busy' && downloads.enabled" class="key block" to="/downloads">Open the download</RouterLink>
      <button v-else-if="!deleting && reason === 'conflict'" type="button" class="key sun block" @click="editor.reload()">Reload album</button>
      <button v-else-if="!deleting && reason !== 'locked'" type="button" class="key sun block" @click="editor.save()">Try again</button>
    </div>
  </div>
  <div v-else-if="editor.staged > 0" class="lib-save" role="group" aria-label="Staged changes">
    <div class="lcd"><span class="lcd-l">{{ editor.staged === 1 ? '1 CHANGE' : `${editor.staged} CHANGES` }}</span></div>
    <button type="button" class="key" @click="editor.discard()">Discard</button>
    <button type="button" class="key sun" @click="editor.save()">Save</button>
  </div>
  <div v-else-if="saved" class="saved" role="status">
    <span class="led ok"></span><span class="grow">{{ saved }}</span><button type="button" class="wbtn" aria-label="Close" @click="editor.outcome = null"><Icon name="close" /></button>
  </div>
</template>

<style scoped>
.rs .row-lcd { flex-direction: row; align-items: center; justify-content: flex-start; gap: 10px; }
.rs .not-saved { flex: none; max-height: 60%; overflow-y: auto; border-top: 1px solid var(--ink); }
.rs .ns-lcd { min-height: 72px; }
.rs .ns-lcd .lcd-big { font-size: 26px; }
.rs .saved { flex: none; display: flex; align-items: center; gap: 10px; padding: 10px 14px; background: var(--win-2); border-top: 1px solid var(--ink); }
</style>
