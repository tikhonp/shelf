<script setup lang="ts">
import { computed, ref } from 'vue'
import type { LibraryAlbum } from '../api/types'
import { usePhone } from '../lib/async'
import { albumCoverUrl } from '../lib/covers'
import { count, size } from '../lib/format'
import { libraryTape } from '../lib/quality'
import { collectInputFiles, uploadMeterCells, useFileDrop } from '../lib/upload'
import { useUpload } from '../stores/upload'
import Cover from './Cover.vue'
import Icon from './Icon.vue'
import Meter from './Meter.vue'

withDefaults(defineProps<{ part?: 'body' | 'footer' | 'both' }>(), { part: 'both' })
const emit = defineEmits<{ openAlbum: [album: LibraryAlbum] }>()

const phone = usePhone(), upload = useUpload(), folderInput = ref<HTMLInputElement>(), filesInput = ref<HTMLInputElement>(), skippedOpen = ref(false)
const { dragging, on: dropOn } = useFileDrop(() => upload.active, async (dt) => { if (await upload.pickDrop(dt)) skippedOpen.value = false })
const two = (n: number) => String(n).padStart(2, '0'), sel = computed(() => upload.selection)
const promotedFrom = computed(() => sel.value?.files.find((f) => f.coverPromoted)?.sourcePath ?? '')
const meter = computed(() => {
  if (upload.phase === 'finishing' || upload.phase === 'indexing') { const t = Math.max(upload.filesTotal, 1); return uploadMeterCells(t, t) }
  if (sel.value?.archive) return { done: Math.min(20, upload.bytesTotal > 0 ? Math.floor((upload.bytesSent / upload.bytesTotal) * 20) : 0), total: 20 }
  return uploadMeterCells(upload.filesDone, upload.filesTotal)
})
const progress = computed(() => {
  const arc = !!sel.value?.archive
  if (upload.phase === 'finishing') return { head: arc ? 'EXTRACTING' : 'VERIFYING', label: arc ? 'ARCHIVE' : 'FILES', sub: upload.currentFile || 'Publishing album folder', status: arc ? 'Extracting archive' : 'Verifying and publishing album' }
  if (upload.phase === 'indexing') return { head: 'INDEXING', label: 'ALBUM', sub: 'Waiting for Shelf to index the album', status: 'Indexing album' }
  return { head: arc ? 'ZIP ARCHIVE' : `${two(upload.filesDone)}/${two(upload.filesTotal)}`, label: arc ? '' : 'FILES', sub: upload.currentFile || 'Starting upload', status: upload.phase === 'uploading' ? 'Uploading files' : '' }
})
const progressPct = computed(() => (upload.bytesTotal > 0 ? Math.min(100, Math.round((upload.bytesSent / upload.bytesTotal) * 100)) : 0))
function onPicked(e: Event) {
  const input = e.target as HTMLInputElement
  if (input.files?.length) { skippedOpen.value = false; upload.pickEntries(collectInputFiles(input.files)) }
  input.value = ''
}
const fileAccept = 'audio/*,.flac,.m4a,.m4b,.mp3,.ogg,.oga,.opus,.wav,.aiff,.aif,.wma,.jpg,.jpeg,.png,.gif,.webp,.bmp,.avif,.lrc,.cue,.log,.txt,.zip,application/zip'
</script>

<template>
  <template v-if="part !== 'footer'">
    <input v-if="upload.phase === 'pick'" ref="folderInput" class="sr" type="file" tabindex="-1" webkitdirectory multiple aria-label="Choose an album folder" @change="onPicked" />
    <input v-if="upload.phase === 'pick'" ref="filesInput" class="sr" type="file" tabindex="-1" multiple :accept="fileAccept" aria-label="Choose audio files or a ZIP archive" @change="onPicked" />
    <div class="up-body col g14" :class="{ 'up-drop': dragging }" v-on="dropOn">
      <div v-if="upload.phase === 'pick'" class="panel col g12">
        <p class="t2">{{ phone ? 'Choose audio files or a ZIP archive to add an album to Shelf.' : 'Choose or drop an album folder, audio files, or a ZIP archive.' }}</p>
        <div class="up-pick-keys">
          <button v-if="!phone" type="button" class="key sun" @click="folderInput?.click()"><Icon name="upload" size="s" />Choose folder</button>
          <button type="button" class="key" :class="{ sun: phone }" @click="filesInput?.click()"><Icon name="upload" size="s" />Choose files or ZIP</button>
        </div>
        <p class="t2 sm">Uploads land in <span class="mono">{{ upload.uploadDir }}/</span>. System files like <span class="mono">.DS_Store</span> are skipped.</p>
      </div>
      <template v-else-if="upload.phase === 'review' && sel">
        <div v-if="sel.error" class="note" role="alert"><span class="led bad"></span><div class="col g4 grow"><span class="bold">Cannot upload this selection</span><span class="bad-text">{{ sel.error }}</span></div></div>
        <template v-else>
          <div class="col g6">
            <label for="up-folder" class="px t2 sm">Folder</label>
            <div class="up-path">
              <span class="up-prefix mono">{{ upload.uploadDir }}/</span>
              <input id="up-folder" class="lib-in" :class="{ 'up-err-in': !!upload.checkError }" type="text" :value="upload.folderName" placeholder="Artist - Album (Year)" autocomplete="off" spellcheck="false" @input="upload.setFolderName(($event.target as HTMLInputElement).value)" />
            </div>
            <p v-if="upload.checkError" class="line g6 bad-text sm" role="alert"><span class="led bad"></span><span>{{ upload.checkError }}</span></p>
            <p v-else-if="upload.checking" class="t2 sm" role="status">Checking folder...</p>
          </div>
          <div class="lib-sum up-sum">
            <div class="lcd"><span class="lcd-big num">{{ sel.archive ? '1' : sel.audioCount }}</span><span class="lcd-l">{{ sel.archive ? 'ZIP' : sel.audioCount === 1 ? 'TRACK' : 'TRACKS' }}</span></div>
            <div class="lcd"><span class="lcd-big num">{{ sel.archive ? 'AUTO' : sel.coverName ? '1' : '0' }}</span><span class="lcd-l">{{ sel.archive ? 'EXTRACT' : 'COVER' }}</span></div>
            <div class="lcd"><span class="lcd-big num">{{ size(sel.totalBytes) }}</span><span class="lcd-l">SIZE</span></div>
          </div>
          <div v-if="!sel.archive" class="up-cover">
            <template v-if="sel.coverName">
              <Cover :url="upload.coverPreviewUrl" :size="52" />
              <div class="two grow"><span class="ttl sm ell">{{ sel.coverName }}</span><span class="sub ell">{{ promotedFrom ? `Renamed from ${promotedFrom} for Navidrome` : 'Album cover file' }}</span></div>
            </template>
            <p v-else class="t2 sm">No cover file found. Audio files may still hold embedded art.</p>
          </div>
          <p v-else class="t2 sm">Shelf extracts the ZIP archive during upload, skips system files, renames a single root cover image for Navidrome, and checks audio files before publishing.</p>
          <div v-for="w in sel.warnings" :key="w" class="note" role="status"><span class="led warn"></span><span class="t2 sm">{{ w }}</span></div>
          <div class="rows up-files" role="list" aria-label="Files to upload">
            <div v-for="f in sel.files" :key="f.sourcePath" class="row up-frow" role="listitem">
              <span class="ell">{{ f.destPath }}<span v-if="f.coverPromoted" class="t2 sm"> (from {{ f.sourcePath }})</span></span>
              <span class="t2 num sm r">{{ size(f.file.size) }}</span>
            </div>
          </div>
        </template>
        <div v-if="sel.skipped.length" class="col g6">
          <button type="button" class="link start sm" :aria-expanded="skippedOpen" @click="skippedOpen = !skippedOpen">{{ skippedOpen ? 'Hide' : 'Show' }} {{ count(sel.skipped.length, 'skipped file') }}</button>
          <div v-if="skippedOpen" class="rows up-files" role="list" aria-label="Skipped files">
            <div v-for="(s, i) in sel.skipped" :key="`${i}:${s.path}`" class="row up-frow" role="listitem"><span class="t2 ell">{{ s.path }}</span><span class="t2 sm r">{{ s.reason }}</span></div>
          </div>
        </div>
      </template>
      <template v-else-if="upload.active">
        <span class="sr" role="status">{{ progress.status }}</span>
        <div class="lcd tight" role="progressbar" :aria-valuenow="progressPct" aria-valuemin="0" aria-valuemax="100" :aria-label="`${progress.head} ${progress.label}, ${size(upload.bytesSent)} of ${size(upload.bytesTotal)}`">
          <div class="line g10"><span class="lcd-big num">{{ progress.head }}</span><span v-if="progress.label" class="lcd-l">{{ progress.label }}</span><span class="lcd-l num end">{{ size(upload.bytesSent) }} / {{ size(upload.bytesTotal) }}</span></div>
          <div class="lcd-l"><span class="ell">{{ progress.sub.toUpperCase() }}</span></div>
        </div>
        <Meter :done="meter.done" :failed="0" :total="meter.total" :running="true" :label="`${size(upload.bytesSent)} of ${size(upload.bytesTotal)} uploaded`" />
        <p class="t2 sm">{{ upload.phase === 'indexing' ? 'The album is on disk. Shelf is indexing it and requesting a Navidrome scan.' : phone ? 'Keep this tab open until the transfer finishes.' : 'Closing this dialog keeps the upload running.' }}</p>
      </template>
      <template v-else-if="upload.phase === 'error'">
        <div class="note" role="alert"><span class="led bad"></span><div class="col g4 grow"><span class="bold">Upload stopped</span><span class="bad-text">{{ upload.error }}</span></div></div>
        <p v-if="upload.session" class="t2 sm">Uploaded {{ size(upload.bytesSent) }} of {{ size(upload.bytesTotal) }}. Try again continues from the last saved chunk.</p>
      </template>
      <template v-else-if="upload.phase === 'done'">
        <div class="note" role="status">
          <span class="led" :class="upload.indexFailed ? 'warn' : 'ok'"></span>
          <div class="col g4 grow">
            <span class="bold">{{ upload.indexFailed ? "Album uploaded. Shelf couldn't index it." : 'Upload finished' }}</span>
            <span v-if="upload.indexFailed" class="t2 sm">The files are saved in <span class="mono">{{ upload.session?.folder }}</span>. Run the index again rather than uploading a second copy.</span>
            <span v-else class="t2 sm">Saved to <span class="mono">{{ upload.session?.folder }}</span>.</span>
            <span v-if="upload.indexFailed && upload.error" class="bad-text sm">{{ upload.error }}</span>
          </div>
        </div>
        <div v-for="w in upload.session?.warnings ?? []" :key="w" class="note" role="status"><span class="led warn"></span><span class="t2 sm">{{ w }}</span></div>
        <div v-if="!upload.indexFailed && upload.albums.length" class="rows up-files" role="list" aria-label="Uploaded albums">
          <div v-for="a in upload.albums" :key="a.id" class="row up-arow" role="listitem">
            <Cover :url="albumCoverUrl(a.id, a.cover_v)" :size="44" />
            <div class="two grow"><span class="ttl sm ell">{{ a.title }}</span><span class="sub ell">{{ [a.artist, count(a.tracks, 'track')].filter(Boolean).join(' · ') }}</span></div>
            <span class="stk" :class="libraryTape(a.quality).cls">{{ libraryTape(a.quality).text }}</span>
            <button type="button" class="key sm" @click="emit('openAlbum', a)">Open</button>
          </div>
        </div>
      </template>
    </div>
  </template>
  <div v-if="part !== 'body' && upload.phase !== 'pick'" class="up-foot" :class="{ 'lib-save': phone }">
    <template v-if="upload.phase === 'review'">
      <button type="button" class="key" @click="upload.reset()">Choose again</button>
      <button v-if="!sel?.error" type="button" class="key sun" :disabled="!upload.canStart" @click="upload.start()">Upload</button>
    </template>
    <template v-else-if="upload.phase === 'uploading'"><span class="grow"></span><button type="button" class="key" :disabled="upload.canceling" @click="upload.cancel()"><Icon name="stop" size="s" />Cancel</button></template>
    <span v-else-if="upload.phase === 'finishing'" class="t2 sm grow">{{ sel?.archive ? 'Extracting archive...' : 'Publishing album...' }}</span>
    <span v-else-if="upload.phase === 'indexing'" class="t2 sm grow">Indexing album...</span>
    <template v-else-if="upload.phase === 'error'"><button type="button" class="key" :disabled="upload.canceling" @click="upload.cancel()">Cancel</button><button type="button" class="key sun" :disabled="upload.canceling" @click="upload.start()">Try again</button></template>
    <template v-else-if="upload.phase === 'done'">
      <button type="button" class="key" @click="upload.reset()">Upload another</button>
      <button v-if="upload.indexFailed" type="button" class="key sun" :disabled="upload.reindexing" @click="upload.retryIndex()">Try indexing again</button>
      <button v-else-if="upload.albums.length === 1" type="button" class="key sun" @click="emit('openAlbum', upload.albums[0]!)">Open album</button>
    </template>
  </div>
</template>

<style scoped>
.rs .up-body { padding: 16px 18px; } .rs .up-body.up-drop { outline: 2px dashed var(--sun); outline-offset: -6px; border-radius: 6px; }
.rs .up-pick-keys { display: flex; flex-wrap: wrap; gap: 10px; } .rs .up-path { display: flex; align-items: center; gap: 8px; }
.rs .up-path .lib-in { padding-right: 10px; } .rs .up-err-in { border-color: var(--red); } .rs .up-cover { display: flex; align-items: center; gap: 12px; }
.rs .up-prefix { flex: none; padding: 0 10px; height: 36px; display: inline-flex; align-items: center; background: var(--win-2); border: 1px solid var(--ink); border-radius: 5px; font-size: 13px; color: var(--text-2); text-transform: none; letter-spacing: normal; }
.rs .up-files { max-height: 220px; overflow-y: auto; scrollbar-width: thin; border: 1px solid var(--ink); border-radius: 6px; background: var(--win-2); }
.rs .up-frow { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 12px; align-items: center; min-height: 34px; padding: 4px 12px; font-size: 13px; }
.rs .up-arow { display: grid; grid-template-columns: 44px minmax(0, 1fr) auto auto; gap: 10px; align-items: center; min-height: 56px; padding: 6px 10px; }
.rs .end { margin-left: auto; } .rs .up-foot { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 10px; padding: 12px 18px 16px; border-top: 1px solid var(--ink); background: var(--win-2); }
@media (max-width: 719px) {
  .rs .up-body { padding: 12px; } .rs .up-path { flex-direction: column; align-items: stretch; gap: 4px; }
  .rs .up-path .lib-in { height: 44px; font-size: 16px; } .rs .up-prefix { height: auto; padding: 4px 8px; align-self: flex-start; }
  .rs .up-sum .lcd { flex-direction: column; align-items: flex-start; gap: 2px; padding: 8px 10px; } .rs .up-sum .lcd-big { font-size: 20px; }
  .rs .up-foot { border-top: 0; padding: 8px; } .rs .up-foot .key { flex: 1; }
}
</style>
