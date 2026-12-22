<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import type { LibraryAlbum } from '../api/types'
import Icon from '../components/Icon.vue'
import LibBulk from '../components/LibBulk.vue'
import LibCoverDialog from '../components/LibCoverDialog.vue'
import LibEditor from '../components/LibEditor.vue'
import LibGuide from '../components/LibGuide.vue'
import LibHistory from '../components/LibHistory.vue'
import LibList from '../components/LibList.vue'
import LibPhoneField from '../components/LibPhoneField.vue'
import LibSaveBar from '../components/LibSaveBar.vue'
import LibSplit from '../components/LibSplit.vue'
import LibTracks from '../components/LibTracks.vue'
import LibUploadContent from '../components/LibUploadContent.vue'
import Modal from '../components/Modal.vue'
import { keepNum, readNum, useFocusTrap, usePhone, vVars } from '../lib/async'
import { keyWord, reversible, slotWords, undoSlot } from '../lib/history'
import { blurActiveInput, useKeys } from '../lib/keys'
import { fieldView, isGuide, mainFields, offersFor } from '../lib/tags'
import { useFileDrop } from '../lib/upload'
import { useBulk } from '../stores/bulk'
import { useEditor } from '../stores/editor'
import { useHelp } from '../stores/help'
import { useHistory } from '../stores/history'
import { useInbox } from '../stores/inbox'
import { libraryQuery, useLibrary } from '../stores/library'
import { usePlayer } from '../stores/player'
import { useUpload } from '../stores/upload'

const route = useRoute(), router = useRouter(), inbox = useInbox(), library = useLibrary(), phone = usePhone(), editor = useEditor(), player = usePlayer(), help = useHelp(), bulk = useBulk(), history = useHistory(), upload = useUpload()
const albumQuery = (extra: Record<string, string> = {}) => libraryQuery(route.query, library.appliedQuery, extra)
const listLoc = () => ({ name: 'library', query: albumQuery() })
const list = ref<InstanceType<typeof LibList>>(), editorPanel = ref<InstanceType<typeof LibEditor>>(), tracksPanel = ref<InstanceType<typeof LibTracks>>(), phoneAskEl = ref<HTMLElement>()
useFocusTrap(phoneAskEl, () => editor.cancelAsks(), { initialSelector: '.ask-keys .key:not(.sun)' })

const id = computed(() => (route.params.id ? Number(route.params.id) : undefined))
const field = computed(() => (typeof route.query.field === 'string' ? route.query.field : ''))
const issues = computed(() => route.query.view === 'issues'), guide = computed(() => route.query.view === 'guide')
const phoneUpload = computed(() => phone.value && !id.value && route.query.upload === '1')
const albumHistory = computed(() => !!id.value && route.query.view === 'history'), historyOpenId = ref<number | null>(null)
const { dragging: deskDrop, on: deskDropOn } = useFileDrop(() => upload.active, (dt) => upload.pickDrop(dt, true))
const isViewingUpload = computed(() => (phone.value ? phoneUpload.value : upload.open))

function openUpload() {
  if (phone.value) void router.push({ name: 'library', query: albumQuery({ upload: '1' }) })
  else upload.open = true
}
function closeUpload() {
  if (phone.value) void router.push(listLoc())
  else upload.open = false
}
function openUploadedAlbum(album: LibraryAlbum) {
  upload.open = false; historyOpen.value = false; bulk.panel = false; upload.reset()
  void router.push({ name: 'album', params: { id: album.id }, query: albumQuery() })
}
watch(() => upload.phase, (next) => {
  if (next === 'done' && !upload.indexFailed && upload.albums.length === 1 && isViewingUpload.value && !(upload.session?.warnings?.length)) {
    openUploadedAlbum(upload.albums[0]!)
  }
})
watch(albumHistory, (on) => { if (!on) historyOpenId.value = null })
const undoChange = computed(() => { const c = albumHistory.value ? history.changes.find((x) => x.id === historyOpenId.value) : undefined; return c && undoSlot(c) ? c : undefined })
const coverOpen = ref(false), historyOpen = ref(route.query.history === '1')
const historyChangeId = computed(() => { const n = Number(Array.isArray(route.query.change) ? route.query.change[0] : route.query.change); return Number.isInteger(n) && n > 0 ? n : null })
watch(() => route.query.history, (h) => { if (h === '1') historyOpen.value = true })

watch(id, (next) => { player.stop(); if (next) { bulk.panel = false; void editor.open(next) } else editor.close() }, { immediate: true })
watch(() => bulk.working, (w) => { if (w && bulk.run?.kind === 'save' && !id.value) bulk.panel = true }, { immediate: true })
watch(() => editor.album?.id, (now) => { if (now && id.value && now !== id.value) void router.replace({ name: 'album', params: { id: now }, query: route.query }) })
watch(() => editor.gone, (gone) => { if (gone !== null) { editor.gone = null; if (gone === id.value) void router.push(listLoc()) } })

const askTitles: Record<string, string> = { split: 'Split this album?', merge: 'Merge these albums?', album_artist: 'Rename the album artist?', shared_cover: 'Change the shared cover?' }
const askTitle = computed(() => { const w = editor.asks ?? []; return w.some((x) => x.kind === 'shared_folder') ? 'Delete these albums?' : w.some((x) => x.kind === 'delete') ? 'Delete this album?' : w.length === 1 ? (askTitles[w[0]!.kind] ?? 'Save anyway?') : 'Save anyway?' })

const stepTrack = (by: number) => { const ts = editor.readable, at = ts.findIndex((t) => t.id === editor.trackId); editor.trackId = ts[Math.max(0, Math.min(ts.length - 1, at === -1 ? (by > 0 ? 0 : ts.length - 1) : at + by))]?.id ?? null }
function accept(n: number) {
  const f = mainFields.find((m) => m.field === editor.cursor); if (!f) return
  const s = offersFor(editor.suggestions, f.field, editor.trackId, !!f.perTrack && !editor.selected, fieldView(editor.scope, f.field, editor.stage), !!f.multi).shown[n]
  if (s) editor.take(s, !!f.multi)
}
function leave(): boolean {
  if (editor.noteOn) { editor.noteOn = null; return true }
  if (coverOpen.value) { coverOpen.value = false; return true }
  if (blurActiveInput()) return true
  if (bulk.panel) { bulk.panel = false; return true }
  if (bulk.selecting) { bulk.toggleSelecting(); return true }
  if (historyOpen.value) { historyOpen.value = false; return true }
  if (albumHistory.value) { void router.push({ query: albumQuery() }); return true }
  if (id.value) { void router.push(listLoc()); return true }
  return !!list.value?.clearRow()
}
const canSwitchAlbum = () => !!id.value && !bulk.selecting && !bulk.panel && !historyOpen.value
useKeys([
  { key: 'Escape', inInput: true, run: leave },
  { key: 's', mod: true, inInput: true, run: () => { if (editor.staged > 0 && !editor.saving) void editor.save() } },
  { key: 'd', mod: true, shift: true, inInput: true, run: () => editor.discard() },
  { key: '/', run: () => list.value?.focusSearch() },
  { key: 'f', run: () => list.value?.toggleFilter() },
  { key: 'u', run: () => { upload.open = !upload.open } },
  { key: 'h', run: () => { historyOpen.value = !historyOpen.value } },
  { key: 'b', run: () => { bulk.panel = !bulk.panel && (bulk.count > 0 || !!bulk.run) } },
  { key: 'x', run: () => !!list.value?.pickRow() },
  { key: 'a', run: () => editorPanel.value?.toggleAll() },
  { key: 'c', run: () => { coverOpen.value = !!id.value } },
  { key: 'r', run: () => { if (editor.cursor) editor.drop(editor.cursor) } },
  { key: '+', run: () => { const c = editor.cursor; if (c && mainFields.find((m) => m.field === c)?.multi) editor.edit(c, [...fieldView(editor.scope, c, editor.stage).values, '']) } },
  { key: 'n', run: () => { editor.noteOn = editor.noteOn ? null : editor.cursor } },
  { key: '1', run: () => accept(0) },
  { key: '2', run: () => accept(1) },
  { key: '3', run: () => accept(2) },
  { key: '[', run: () => stepTrack(-1) },
  { key: ']', run: () => stepTrack(1) },
  { key: '0', run: () => { editor.trackId = null } },
  { key: ' ', run: () => { const t = editor.selected ?? player.track ?? editor.readable[0]; if (!t) return false; player.toggle(t); return true } },
  { key: 'ArrowLeft', run: () => !!tracksPanel.value?.skip(-10) },
  { key: 'ArrowRight', run: () => !!tracksPanel.value?.skip(10) },
  { key: 'i', run: () => { const i = editor.album?.issues.find((x) => !isGuide(x.kind) && editor.fixable(x)); if (!i) return false; editor.applyFix(i); return true } },
  { key: 'Enter', run: () => {
    const rowId = list.value?.rowAlbumId()
    if (!id.value || (rowId && rowId !== id.value)) return !!list.value?.openRow()
    const input = document.querySelector<HTMLElement>(`[data-target="${editor.cursor}"] input`)
    if (!input) return false
    input.focus()
    return true
  } },
  { key: 'ArrowUp', run: () => !!list.value?.step(-1, canSwitchAlbum()) },
  { key: 'ArrowDown', run: () => !!list.value?.step(1, canSwitchAlbum()) },
  { key: 'k', run: () => !!list.value?.step(-1, canSwitchAlbum()) },
  { key: 'j', run: () => !!list.value?.step(1, canSwitchAlbum()) },
], { enabled: () => !editor.asks && !editor.deleting })
onBeforeUnmount(() => { help.note = null; editor.close() })

const listW = ref(readNum('library.list', 372)), tracksW = ref(readNum('library.tracks', 322))
const moveList = (d: number) => { listW.value = Math.min(720, Math.max(280, listW.value + d)); keepNum('library.list', listW.value) }
const moveTracks = (d: number) => { tracksW.value = Math.min(560, Math.max(240, tracksW.value - d)); keepNum('library.tracks', tracksW.value) }
const widths = computed(() => ({ '--list-w': `${listW.value}px`, '--tracks-w': `${tracksW.value}px` }))
const saveSlot = computed(() => editor.staged > 0 || !!editor.saving || !!editor.deleting || !!editor.outcome)
</script>

<template>
  <div v-if="phone" class="stack">
    <section v-if="phoneUpload" class="win" aria-labelledby="lu-t">
      <div class="tb">
        <button type="button" class="wbtn" aria-label="Back to library" @click="closeUpload()"><Icon name="back" /></button>
        <h1 id="lu-t">Upload album</h1>
        <span class="stripes"></span>
        <span v-if="upload.active" class="led run blink" title="Upload in progress"></span>
      </div>
      <div class="vscroll"><LibUploadContent part="body" @open-album="openUploadedAlbum" /></div>
    </section>
    <LibList v-else-if="!id" :class="{ 'has-inbox': inbox.enabled }" @upload="openUpload()">
      <template #caps>
        <button type="button" class="wbtn txt up-cap" :aria-label="upload.active ? 'Upload album, upload in progress' : 'Upload album'" @click="openUpload()">
          <Icon name="upload" size="s" /><span class="up-lbl">Upload</span>
          <span v-if="upload.active" class="led run blink" title="Upload in progress"></span>
        </button>
        <RouterLink v-if="inbox.enabled" class="wbtn txt inbox-cap" to="/inbox">Inbox<template v-if="inbox.info?.pending"><span class="led" :title="`${inbox.info.pending} to review`"></span><span class="sr">, {{ inbox.info.pending }} to review</span></template></RouterLink>
      </template>
    </LibList>
    <section v-else-if="guide" class="win" aria-labelledby="lg-t"><div class="tb"><button type="button" class="wbtn" aria-label="Back to the album" @click="router.push({ query: albumQuery() })"><Icon name="back" /></button><h1 id="lg-t">Tagging guide</h1><span class="stripes"></span></div><div class="vscroll"><LibGuide /></div></section>
    <LibHistory v-else-if="id && albumHistory" v-model:open="historyOpenId" :album-id="id" :change-id="historyChangeId" />
    <LibPhoneField v-else-if="field" :field="field" />
    <LibEditor v-else :view="issues ? 'issues' : 'album'" @cover="coverOpen = true" />
    <div v-if="phoneUpload && upload.phase !== 'pick'" class="win slot tall"><LibUploadContent part="footer" @open-album="openUploadedAlbum" /></div>
    <div v-if="id && player.track" class="win slot" role="group" aria-label="Player"><LibTracks part="player" /></div>
    <div v-if="help.note" class="win slot tall" role="note"><div class="lib-note"><span class="line g8"><span class="grow bold">{{ help.note.title }}</span><button type="button" class="wbtn" aria-label="Close the note" @click="help.note = null"><Icon name="close" /></button></span><p class="t2">{{ help.note.text }}</p><button v-if="!albumHistory" type="button" class="link start" @click="router.push({ query: albumQuery({ view: 'guide' }) }); help.note = null">Tagging guide</button></div></div>
    <section v-if="editor.asks" ref="phoneAskEl" class="win slot tall" role="alertdialog" aria-modal="true" aria-labelledby="ask-t" aria-describedby="ask-d">
      <div class="tb"><span class="led warn"></span><h2 id="ask-t" class="ell">{{ askTitle }}</h2><span class="stripes"></span></div>
      <div id="ask-d" class="col g10 ask-body"><p v-for="w in editor.asks" :key="w.kind">{{ w.message }}</p></div>
      <div class="ask-keys"><button type="button" class="key" @click="editor.cancelAsks()">Cancel</button><button type="button" class="key sun" @click="editor.confirmAsks()">{{ editor.askKey }}</button></div>
    </section>
    <div v-else-if="undoChange" class="win slot tall">
      <div v-if="reversible(undoChange)" class="lib-save" role="group" :aria-label="`${undoChange.undone ? 'Redo' : 'Undo'} ${undoChange.run ? 'the run' : 'this Save'}`"><div class="lcd"><span class="lcd-l">{{ slotWords(undoChange, history.details[undoChange.id]?.files) }}</span></div><button type="button" class="key" :disabled="history.busy(undoChange)" @click="history.reverse(undoChange)">{{ keyWord(undoChange) }}</button></div>
      <div v-else class="lib-save" role="status"><div class="lcd row-lcd"><span class="led run blink"></span><span class="lcd-l">{{ slotWords(undoChange, history.details[undoChange.id]?.files) }}</span></div></div>
    </div>
    <div v-else-if="id && saveSlot && !albumHistory" class="win slot tall"><LibSaveBar /></div>
  </div>
  <main v-else v-vars="widths" class="lib-main" :class="{ 'lib-drop': deskDrop }" v-on="deskDropOn">
    <LibList ref="list" class="list" :class="{ wide: !id && !historyOpen && !bulk.panel }" :current="id" @upload="openUpload()">
      <template #caps>
        <button type="button" class="wbtn txt up-cap" :aria-pressed="upload.open" @click="upload.open = !upload.open">
          Upload<template v-if="upload.active"><span class="led run blink" title="Upload in progress"></span><span class="sr">, upload in progress</span></template>
        </button>
        <button type="button" class="wbtn txt" :aria-pressed="bulk.selecting" @click="bulk.toggleSelecting()">Select</button>
        <button type="button" class="wbtn txt" :aria-pressed="historyOpen" @click="historyOpen = !historyOpen">History</button>
      </template>
    </LibList>
    <template v-if="bulk.panel"><LibSplit label="album list" @move="moveList" /><LibBulk class="editor" /></template>
    <template v-else-if="historyOpen"><LibSplit label="album list" @move="moveList" /><LibHistory class="editor" :change-id="historyChangeId" @close="historyOpen = false" /></template>
    <template v-else-if="id && albumHistory"><LibSplit label="album list" @move="moveList" /><LibHistory class="editor" :album-id="id" :change-id="historyChangeId" @close="router.push(listLoc())" @editor="router.push({ query: albumQuery() })" /></template>
    <template v-else-if="id"><LibSplit label="album list" @move="moveList" /><LibEditor ref="editorPanel" class="editor" @close="router.push(listLoc())" @cover="coverOpen = true" @history="router.push({ query: albumQuery({ view: 'history' }) })" /><LibSplit label="track list" @move="moveTracks" /><section class="win tracks" aria-labelledby="ld-t"><div class="tb"><h2 id="ld-t">Tracks</h2><span class="stripes"></span></div><LibTracks ref="tracksPanel" part="both" /></section></template>
    <Modal v-if="editor.asks" :title="askTitle" role="alertdialog" led="warn" :closable="false" max-width="480px" describedby="ask-d" @close="editor.cancelAsks()"><div id="ask-d" class="col g10 ask-body"><p v-for="w in editor.asks" :key="w.kind">{{ w.message }}</p></div><div class="ask-keys"><button type="button" class="key" @click="editor.cancelAsks()">Cancel</button><button type="button" class="key sun" @click="editor.confirmAsks()">{{ editor.askKey }}</button></div></Modal>
  </main>
  <LibCoverDialog v-if="coverOpen" @close="coverOpen = false" />
  <Modal v-if="!phone && upload.open" title="Upload album" title-id="du-t" :led="upload.active ? 'run blink' : undefined" max-width="640px" @close="upload.open = false">
    <LibUploadContent part="both" @open-album="openUploadedAlbum" />
  </Modal>
</template>

<style scoped>
.rs .wbtn.inbox-cap, .rs .wbtn.up-cap { position: relative; gap: 6px; } .rs .wbtn.inbox-cap .led { --c: var(--sun); width: 9px; height: 9px; } .rs .wbtn.up-cap .led { width: 9px; height: 9px; }
.rs .list { flex: 0 0 var(--list-w, 372px); } .rs .list.wide, .rs .editor { flex: 1 1 0; } .rs .tracks { flex: 0 0 var(--tracks-w, 322px); }
.rs .lib-main.lib-drop > .win { outline: 2px dashed var(--sun); outline-offset: -4px; }
@media (max-width: 540px) { .rs .wbtn.up-cap { min-width: 30px; gap: 5px; padding: 0 6px; } .rs .wbtn.up-cap .up-lbl { display: none; } }
@media (max-width: 480px) { .rs .wbtn.inbox-cap { gap: 5px; padding: 0 7px; } }
</style>
