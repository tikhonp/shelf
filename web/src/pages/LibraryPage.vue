<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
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
import Modal from '../components/Modal.vue'
import { keepNum, readNum, useFocusTrap, usePhone, vVars } from '../lib/async'
import { keyWord, reversible, slotWords, undoSlot } from '../lib/history'
import { keyGroups, libraryAction } from '../lib/libraryKeys'
import { fieldView, isGuide, mainFields, offersFor } from '../lib/tags'
import { useBulk } from '../stores/bulk'
import { useEditor } from '../stores/editor'
import { useHelp } from '../stores/help'
import { useHistory } from '../stores/history'
import { useInbox } from '../stores/inbox'
import { usePlayer } from '../stores/player'

const route = useRoute(), router = useRouter(), inbox = useInbox(), phone = usePhone(), editor = useEditor(), player = usePlayer(), help = useHelp(), bulk = useBulk(), history = useHistory()
const list = ref<InstanceType<typeof LibList>>(), editorPanel = ref<InstanceType<typeof LibEditor>>(), tracksPanel = ref<InstanceType<typeof LibTracks>>(), phoneAskEl = ref<HTMLElement>()
useFocusTrap(phoneAskEl, () => editor.cancelAsks(), { initialSelector: '.ask-keys .key:not(.sun)' })

const id = computed(() => (route.params.id ? Number(route.params.id) : undefined))
const field = computed(() => (typeof route.query.field === 'string' ? route.query.field : ''))
const issues = computed(() => route.query.view === 'issues'), guide = computed(() => route.query.view === 'guide')
const albumHistory = computed(() => !!id.value && route.query.view === 'history'), historyOpenId = ref<number | null>(null)
watch(albumHistory, (on) => { if (!on) historyOpenId.value = null })
const undoChange = computed(() => { const c = albumHistory.value ? history.changes.find((x) => x.id === historyOpenId.value) : undefined; return c && undoSlot(c) ? c : undefined })
const coverOpen = ref(false), historyOpen = ref(route.query.history === '1')
const historyChangeId = computed(() => { const n = Number(Array.isArray(route.query.change) ? route.query.change[0] : route.query.change); return Number.isInteger(n) && n > 0 ? n : null })
watch(() => route.query.history, (h) => { if (h === '1') historyOpen.value = true })

watch(id, (next) => { player.stop(); if (next) { bulk.panel = false; void editor.open(next) } else editor.close() }, { immediate: true })
watch(() => bulk.working, (w) => { if (w && bulk.run?.kind === 'save' && !id.value) bulk.panel = true }, { immediate: true })
watch(() => editor.album?.id, (now) => { if (now && id.value && now !== id.value) void router.replace({ name: 'album', params: { id: now }, query: route.query }) })
watch(() => editor.gone, (gone) => { if (gone !== null) { editor.gone = null; if (gone === id.value) void router.push({ name: 'library' }) } })

const askTitles: Record<string, string> = { split: 'Split this album?', merge: 'Merge these albums?', album_artist: 'Rename the album artist?', shared_cover: 'Change the shared cover?' }
const askTitle = computed(() => { const w = editor.asks ?? []; return w.some((x) => x.kind === 'shared_folder') ? 'Delete these albums?' : w.some((x) => x.kind === 'delete') ? 'Delete this album?' : w.length === 1 ? (askTitles[w[0]!.kind] ?? 'Save anyway?') : 'Save anyway?' })
const helpCols = [keyGroups.slice(0, 2), keyGroups.slice(2, 3), keyGroups.slice(3)]

const stepTrack = (by: number) => { const ts = editor.readable, at = ts.findIndex((t) => t.id === editor.trackId); editor.trackId = ts[Math.max(0, Math.min(ts.length - 1, at === -1 ? (by > 0 ? 0 : ts.length - 1) : at + by))]?.id ?? null }
function accept(n: number) {
  const f = mainFields.find((m) => m.field === editor.cursor); if (!f) return
  const s = offersFor(editor.suggestions, f.field, editor.trackId, !!f.perTrack && !editor.selected, fieldView(editor.scope, f.field, editor.stage), !!f.multi).shown[n]
  if (s) editor.take(s, !!f.multi)
}
function leave() {
  editor.noteOn = null
  if (help.sheet) help.sheet = null; else if (coverOpen.value) coverOpen.value = false
  else if (document.activeElement instanceof HTMLElement && document.activeElement.tagName === 'INPUT') document.activeElement.blur()
  else if (bulk.panel) bulk.panel = false; else if (historyOpen.value) historyOpen.value = false
  else if (albumHistory.value) void router.push({ query: {} }); else if (id.value) void router.push({ name: 'library' })
}
const actions: Record<string, () => void> = {
  search: () => list.value?.focusSearch(), filter: () => list.value?.toggleFilter(), history: () => (historyOpen.value = !historyOpen.value),
  bulk: () => (bulk.panel = !bulk.panel && (bulk.count > 0 || !!bulk.run)), 'select-row': () => list.value?.pickRow(),
  guide: () => (help.sheet = 'guide'), keys: () => (help.sheet = 'keys'), 'all-fields': () => editorPanel.value?.toggleAll(),
  cover: () => (coverOpen.value = !!id.value), revert: () => editor.cursor && editor.drop(editor.cursor),
  'add-value': () => { const c = editor.cursor; if (c && mainFields.find((m) => m.field === c)?.multi) editor.edit(c, [...fieldView(editor.scope, c, editor.stage).values, '']) },
  note: () => (editor.noteOn = editor.noteOn ? null : editor.cursor), 'suggest-1': () => accept(0), 'suggest-2': () => accept(1), 'suggest-3': () => accept(2),
  'track-prev': () => stepTrack(-1), 'track-next': () => stepTrack(1), 'track-all': () => (editor.trackId = null),
  play: () => { const t = editor.selected ?? player.track ?? editor.readable[0]; if (t) player.toggle(t) },
  back: () => tracksPanel.value?.skip(-10), forward: () => tracksPanel.value?.skip(10),
  save: () => { if (editor.staged > 0 && !editor.saving) void editor.save() }, discard: () => editor.discard(),
  fix: () => { const i = editor.album?.issues.find((x) => !isGuide(x.kind) && editor.fixable(x)); if (i) editor.applyFix(i) },
  edit: () => (!id.value ? list.value?.openRow() : document.querySelector<HTMLElement>(`[data-target="${editor.cursor}"] input`)?.focus()),
  leave, 'row-up': () => list.value?.moveRow(-1), 'row-down': () => list.value?.moveRow(1),
}
const onKey = (e: KeyboardEvent) => { if (!e.defaultPrevented && !phone.value && !editor.asks && !editor.deleting && !document.querySelector('[aria-modal="true"]')) { const a = libraryAction(e); if (a && (!(help.sheet || coverOpen.value) || a === 'leave')) { e.preventDefault(); actions[a]?.() } } }
onMounted(() => document.addEventListener('keydown', onKey))
onBeforeUnmount(() => { document.removeEventListener('keydown', onKey); help.sheet = null; help.note = null; editor.close() })

const listW = ref(readNum('library.list', 372)), tracksW = ref(readNum('library.tracks', 322))
const moveList = (d: number) => { listW.value = Math.min(720, Math.max(280, listW.value + d)); keepNum('library.list', listW.value) }
const moveTracks = (d: number) => { tracksW.value = Math.min(560, Math.max(240, tracksW.value - d)); keepNum('library.tracks', tracksW.value) }
const widths = computed(() => ({ '--list-w': `${listW.value}px`, '--tracks-w': `${tracksW.value}px` }))
const saveSlot = computed(() => editor.staged > 0 || !!editor.saving || !!editor.deleting || !!editor.outcome)
</script>

<template>
  <div v-if="phone" class="stack">
    <LibList v-if="!id"><template v-if="inbox.enabled" #caps><RouterLink class="wbtn txt inbox-cap" to="/inbox">Inbox<template v-if="inbox.info?.pending"><span class="led" :title="`${inbox.info.pending} to review`"></span><span class="sr">, {{ inbox.info.pending }} to review</span></template></RouterLink></template></LibList>
    <section v-else-if="guide" class="win" aria-labelledby="lg-t"><div class="tb"><button type="button" class="wbtn" aria-label="Back to the album" @click="router.push({ query: {} })"><Icon name="back" /></button><h1 id="lg-t">Tagging guide</h1><span class="stripes"></span></div><div class="vscroll"><LibGuide /></div></section>
    <LibHistory v-else-if="id && albumHistory" v-model:open="historyOpenId" :album-id="id" :change-id="historyChangeId" />
    <LibPhoneField v-else-if="field" :field="field" />
    <LibEditor v-else :view="issues ? 'issues' : 'album'" @cover="coverOpen = true" />
    <div v-if="id && player.track" class="win slot" role="group" aria-label="Player"><LibTracks part="player" /></div>
    <div v-if="help.note" class="win slot tall" role="note"><div class="lib-note"><span class="line g8"><span class="grow bold">{{ help.note.title }}</span><button type="button" class="wbtn" aria-label="Close the note" @click="help.note = null"><Icon name="close" /></button></span><p class="t2">{{ help.note.text }}</p><button v-if="!albumHistory" type="button" class="link start" @click="router.push({ query: { view: 'guide' } }); help.note = null">Tagging guide</button></div></div>
    <section v-if="editor.asks" ref="phoneAskEl" class="win slot tall" role="alertdialog" aria-modal="true" aria-labelledby="ask-t" aria-describedby="ask-d">
      <div class="tb"><span class="led warn"></span><h2 id="ask-t">{{ askTitle }}</h2><span class="stripes"></span></div>
      <div id="ask-d" class="col g10 ask-body"><p v-for="w in editor.asks" :key="w.kind">{{ w.message }}</p></div>
      <div class="ask-keys"><button type="button" class="key" @click="editor.cancelAsks()">Cancel</button><button type="button" class="key sun" @click="editor.confirmAsks()">{{ editor.askKey }}</button></div>
    </section>
    <div v-else-if="undoChange" class="win slot tall">
      <div v-if="reversible(undoChange)" class="lib-save" role="group" :aria-label="`${undoChange.undone ? 'Redo' : 'Undo'} ${undoChange.run ? 'the run' : 'this Save'}`"><div class="lcd"><span class="lcd-l">{{ slotWords(undoChange, history.details[undoChange.id]?.files) }}</span></div><button type="button" class="key" :disabled="history.busy(undoChange)" @click="history.reverse(undoChange)">{{ keyWord(undoChange) }}</button></div>
      <div v-else class="lib-save" role="status"><div class="lcd row-lcd"><span class="led run blink"></span><span class="lcd-l">{{ slotWords(undoChange, history.details[undoChange.id]?.files) }}</span></div></div>
    </div>
    <div v-else-if="id && saveSlot && !albumHistory" class="win slot tall"><LibSaveBar /></div>
  </div>
  <main v-else v-vars="widths" class="lib-main">
    <LibList ref="list" class="list" :class="{ wide: !id && !historyOpen && !bulk.panel }" :current="id"><template #caps><button type="button" class="wbtn txt" :aria-pressed="bulk.selecting" @click="bulk.toggleSelecting()">Select</button><button type="button" class="wbtn txt" :aria-pressed="historyOpen" @click="historyOpen = !historyOpen">History</button></template></LibList>
    <template v-if="bulk.panel"><LibSplit label="album list" @move="moveList" /><LibBulk class="editor" /></template>
    <template v-else-if="historyOpen"><LibSplit label="album list" @move="moveList" /><LibHistory class="editor" :change-id="historyChangeId" @close="historyOpen = false" /></template>
    <template v-else-if="id && albumHistory"><LibSplit label="album list" @move="moveList" /><LibHistory class="editor" :album-id="id" :change-id="historyChangeId" @close="router.push({ name: 'library' })" @editor="router.push({ query: {} })" /></template>
    <template v-else-if="id"><LibSplit label="album list" @move="moveList" /><LibEditor ref="editorPanel" class="editor" @close="router.push({ name: 'library' })" @cover="coverOpen = true" @history="router.push({ query: { view: 'history' } })" /><LibSplit label="track list" @move="moveTracks" /><section class="win tracks" aria-labelledby="ld-t"><div class="tb"><h2 id="ld-t">Tracks</h2><span class="stripes"></span></div><LibTracks ref="tracksPanel" part="both" /></section></template>
    <Modal v-if="editor.asks" :title="askTitle" role="alertdialog" led="warn" :closable="false" max-width="480px" describedby="ask-d" @close="editor.cancelAsks()"><div id="ask-d" class="col g10 ask-body"><p v-for="w in editor.asks" :key="w.kind">{{ w.message }}</p></div><div class="ask-keys"><button type="button" class="key" @click="editor.cancelAsks()">Cancel</button><button type="button" class="key sun" @click="editor.confirmAsks()">{{ editor.askKey }}</button></div></Modal>
  </main>
  <LibCoverDialog v-if="coverOpen" @close="coverOpen = false" />
  <Modal v-if="help.sheet" title="Help" title-id="dk-t" max-width="960px" @close="help.sheet = null">
    <div class="help-seg"><div class="segk" role="radiogroup" aria-label="Help section"><button type="button" role="radio" :aria-checked="help.sheet === 'guide'" @click="help.sheet = 'guide'">Tagging guide</button><button type="button" role="radio" :aria-checked="help.sheet === 'keys'" @click="help.sheet = 'keys'">Keyboard</button></div></div>
    <div class="help-body">
      <LibGuide v-if="help.sheet === 'guide'" />
      <div v-else class="help-keys"><div v-for="(col, n) in helpCols" :key="n" class="col"><template v-for="g in col" :key="g.name"><h3 class="px t3">{{ g.name }}</h3><div v-for="k in g.keys" :key="k.what" class="kc-row"><span>{{ k.what }}</span><span class="kc-keys"><kbd v-for="c in k.keys" :key="c" class="kc">{{ c }}</kbd></span></div></template></div></div>
    </div>
  </Modal>
</template>

<style scoped>
.rs .inbox-cap { position: relative; gap: 6px; } .rs .inbox-cap .led { --c: var(--sun); width: 9px; height: 9px; }
.rs .list { flex: 0 0 var(--list-w, 372px); } .rs .list.wide, .rs .editor { flex: 1 1 0; } .rs .tracks { flex: 0 0 var(--tracks-w, 322px); }
.rs .help-seg { padding: 12px 18px 0; } .rs .help-body { max-height: calc(100dvh - 190px); overflow-y: auto; scrollbar-width: thin; }
.rs .help-keys { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(270px, 100%), 1fr)); gap: 8px 28px; padding: 6px 18px 20px; } .rs .help-keys h3 { padding: 10px 0 6px; font-size: 12px; }
</style>
