<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { proposalOrigin } from '../api/agents'
import { errorText, get } from '../api/client'
import type { Download, DownloadList, LibraryChange } from '../api/types'
import { useMinute, usePhone } from '../lib/async'
import { runSub, runTitle } from '../lib/bulk'
import { ago, count, downloadResultWord, finishedAt, longDate } from '../lib/format'
import { changeTags, changeTagWords, changeTitle, deletedLines, historyLines, keyWord, reversible, runNote, stateClass, stateWord, uploadedLines } from '../lib/history'
import { historyNote } from '../lib/notes'
import { useDownloads } from '../stores/downloads'
import { useEditor } from '../stores/editor'
import { useHelp } from '../stores/help'
import { useHistory } from '../stores/history'
import { useInbox } from '../stores/inbox'
import { libraryQuery, useLibrary } from '../stores/library'
import { useSources } from '../stores/sources'
import Icon from './Icon.vue'
import LibTip from './LibTip.vue'
import ScrollMore from './ScrollMore.vue'

const props = defineProps<{ albumId?: number; changeId?: number | null }>()
defineEmits<{ close: []; editor: [] }>()
const open = defineModel<number | null>('open', { default: null })
const phone = usePhone(), history = useHistory(), editor = useEditor(), downloadsStore = useDownloads(), help = useHelp(), inbox = useInbox(), library = useLibrary(), sources = useSources(), route = useRoute(), router = useRouter(), now = useMinute()
const scroller = ref<HTMLElement>(), asking = ref(false), missingChange = ref<number | null>(null), downloads = ref<Download[]>([])
const isAlbum = computed(() => props.albumId !== undefined)

let focusSeq = 0
async function focusChange(target: number | null | undefined) {
  const seq = ++focusSeq; missingChange.value = null; if (!target || history.error) return
  while (!history.changes.some((c) => c.id === target) && history.next !== null) {
    const prev = history.next
    try { await history.more() } catch (err) { if (seq === focusSeq) history.error = errorText(err); return }
    if (seq !== focusSeq || history.next === prev) break
  }
  if (seq !== focusSeq) return
  if (!history.changes.some((c) => c.id === target)) { if (!history.error) missingChange.value = target; return }
  open.value = target; if (!history.details[target]) void history.open(target); await nextTick()
  if (seq === focusSeq) scroller.value?.querySelector<HTMLElement>(`[data-change="${target}"]`)?.scrollIntoView?.({ block: 'center' })
}
watch(() => props.albumId, async (id, prev) => {
  if (prev !== undefined) open.value = null
  await history.load(id ?? null); await focusChange(props.changeId)
}, { immediate: true })
watch(() => props.changeId, (t) => { if (t) void focusChange(t) })
watch([() => editor.album?.folder, () => downloadsStore.enabled, () => props.albumId], async ([folder, on, id]) => {
  downloads.value = []; if (!id || !folder || on !== true) return
  try { const page = await get<DownloadList>(`/api/downloads?folder=${encodeURIComponent(folder)}`); if (editor.album?.folder === folder && downloadsStore.enabled === true) downloads.value = page.downloads } catch {}
}, { immediate: true })

const toggle = (c: LibraryChange) => { const next = open.value === c.id ? null : c.id; open.value = next; if (next !== null && !history.details[c.id]) void history.open(c.id) }
const downloadedAt = (d: Download) => d.finished_at ?? d.created_at
const what = (c: LibraryChange) => (c.kind === 'delete' || c.kind === 'upload' ? '' : c.tags > 0 ? c.tags : c.cover ? 'Cover' : 0)
const linesOf = (c: LibraryChange) => historyLines(history.details[c.id]?.files ?? [], !isAlbum.value && !!c.run)
const proposalOf = (c: LibraryChange) => proposalOrigin(c.origin ?? '')
const clear = async () => { await history.clear(); asking.value = false }
const opened = computed(() => history.changes.find((c) => c.id === open.value))
const toggleNote = () => (help.note = help.note ? null : { title: 'History', text: historyNote(opened.value) })
watch(opened, (c) => { if (phone.value && help.note?.title === 'History') help.note = { title: 'History', text: historyNote(c) } })
onBeforeUnmount(() => { if (help.note?.title === 'History') help.note = null })
</script>

<template>
  <section class="win" :aria-labelledby="phone ? 'lh-t' : isAlbum ? 'ld-ah' : 'ld-h'">
    <div class="tb">
      <template v-if="phone"><button type="button" class="wbtn" aria-label="Back to the album" @click="router.push({ query: libraryQuery(route.query, library.appliedQuery) })"><Icon name="back" /></button><h1 id="lh-t">History</h1><span class="stripes"></span><button type="button" class="wbtn q" aria-label="Note on this page" :aria-pressed="!!help.note" @click="toggleNote">?</button></template>
      <template v-else-if="isAlbum"><h2 id="ld-ah">History</h2><span class="stripes"></span><span v-if="editor.album" class="on-tb ell">{{ editor.album.title }}</span><button type="button" class="wbtn txt" aria-pressed="true" @click="$emit('editor')">History</button><button type="button" class="wbtn" aria-label="Close the album" @click="$emit('close')"><Icon name="close" /></button></template>
      <template v-else><h2 id="ld-h">History</h2><span class="stripes"></span><button v-if="history.changes.length" type="button" class="wbtn txt" @click="asking = true">Clear history</button><button type="button" class="wbtn" aria-label="Close history" @click="$emit('close')"><Icon name="close" /></button></template>
    </div>
    <div v-if="asking" class="note ask" role="alertdialog" aria-label="Clear history"><div class="two grow"><span class="bold">Clear history?</span><span class="sub">Undo and redo go with it. No file changes.</span></div><button type="button" class="key sm" @click="asking = false">Cancel</button><button type="button" class="key sm sun" @click="clear">Clear</button></div>

    <div ref="scroller" :class="phone ? 'vscroll' : 'list'">
      <div v-if="phone && editor.album" class="lib-h flat top"><span class="ell">{{ editor.album.title }}</span><span class="low ell">{{ editor.album.artist }}</span></div>
      <p v-if="history.error" class="bad-text pad" role="alert">{{ history.error }}</p>
      <p v-else-if="missingChange" class="t2 sm pad" role="status">Change {{ missingChange }} is no longer in history.</p>
      <div v-if="!history.loading && !history.changes.length" class="pad"><div class="lcd lcd-state"><div class="lcd-big">NO SAVES</div></div></div>
      <div v-else class="rows" :role="phone ? undefined : 'table'" :aria-label="isAlbum && editor.album ? `History of ${editor.album.title}` : 'History'">
        <div v-if="!phone" class="row thead" :class="isAlbum ? 'g-ah' : 'g-lh'" role="row"><span role="columnheader">When</span><span role="columnheader">{{ isAlbum ? 'Change' : 'Album or run' }}</span><span role="columnheader" class="r">Tags</span><span role="columnheader">State</span><span role="columnheader"><span class="sr">Actions</span></span></div>
        <template v-for="c in history.changes" :key="c.id">
          <button v-if="phone" type="button" class="row ah-prow" :class="{ cur: open === c.id }" :data-change="c.id" :aria-expanded="open === c.id" @click="toggle(c)">
            <span class="two"><span class="ttl"><span class="ell">{{ changeTitle(c) }}</span></span><span class="sub ell"><span class="by">By {{ c.author || 'Unknown' }}</span> · {{ ago(c.created_at, now) }}</span></span>
            <span class="lib-q"><span class="pill" :class="stateClass(c)">{{ stateWord(c) }}</span><span class="sub num">{{ changeTagWords(c) }}</span></span>
          </button>
          <div v-else class="row" :class="[isAlbum ? 'g-ah' : 'g-lh', { cur: open === c.id }]" :data-change="c.id" role="row">
            <span role="cell" class="t2 num sm"><LibTip v-if="isAlbum" :note="longDate(c.created_at)">{{ ago(c.created_at, now) }}</LibTip><template v-else>{{ finishedAt(c.created_at, now) }}</template></span>
            <button type="button" class="lib-open two" :aria-expanded="open === c.id" @click="toggle(c)">
              <span class="ttl"><span class="ell">{{ isAlbum ? changeTitle(c) : c.run ? runTitle(c.run.fixes) : c.kind === 'delete' ? `Deleted: ${c.title}` : c.kind === 'upload' ? `Uploaded: ${c.title}` : c.title }}</span></span>
              <span v-if="isAlbum" class="sub ell"><span class="by">By {{ c.author || 'Unknown' }}</span><template v-if="c.run"> · Run on {{ count(c.run.albums, 'album') }}, undone together</template><template v-else-if="c.tracks > 0"> · {{ count(c.tracks, 'track') }}</template></span>
              <span v-else class="sub ell">{{ [`Change ${c.id}`, c.run ? runSub(c.run) : c.artist, `By ${c.author || 'Unknown'}`].filter(Boolean).join(' · ') }}</span>
            </button>
            <span role="cell" class="num sm r">{{ isAlbum ? changeTags(c) : what(c) }}</span>
            <span role="cell"><span class="pill" :class="stateClass(c)">{{ stateWord(c) }}</span></span>
            <button v-if="reversible(c)" type="button" class="key sm r" :disabled="history.busy(c)" @click="history.reverse(c)"><LibTip v-if="isAlbum" :note="runNote(c)">{{ keyWord(c) }}</LibTip><template v-else>{{ c.undone ? 'Redo' : 'Undo' }}</template></button>
            <span v-else-if="isAlbum" role="cell"></span>
          </div>
          <p v-if="proposalOf(c) !== null" class="origin t2 sm">From a reviewed proposal: <RouterLink v-if="inbox.enabled" :to="`/inbox/${proposalOf(c)}`">proposal {{ proposalOf(c) }}</RouterLink><span v-else>proposal {{ proposalOf(c) }}</span></p>
          <p v-if="history.conflicts[c.id]" class="conflict t2" role="status">{{ count(history.conflicts[c.id]!.length, 'field') }} changed since then and stayed: {{ [...new Set(history.conflicts[c.id]!.map((x) => x.key))].join(', ') }}.</p>
          <div v-if="open === c.id" class="lib-ba">
            <template v-if="c.kind === 'delete'"><div v-for="l in deletedLines(c)" :key="l.label" class="row g-del"><span class="t2">{{ l.label }}</span><span class="ell">{{ l.value }}</span></div><p v-if="c.error" class="t2 del-err">{{ c.error }}</p></template>
            <template v-else-if="c.kind === 'upload'"><div v-for="l in uploadedLines(c)" :key="l.label" class="row g-del"><span class="t2">{{ l.label }}</span><span class="ell">{{ l.value }}</span></div></template>
            <template v-else-if="phone"><p v-if="c.run" class="ah-note t2 sm">Run on {{ count(c.run.albums, 'album') }}, undone together. The lines below are this album's.</p><div v-for="l in linesOf(c)" :key="l.track + l.key + l.before" class="ah-pline"><span class="mono">{{ l.key }} · {{ l.track }}</span><span class="t2">Before</span><span>{{ l.before || 'Empty' }}</span><span class="t2">After</span><span class="bold">{{ l.after || 'Empty' }}</span></div></template>
            <template v-else><div class="row thead g-ba flat"><span>Track</span><span>Tag</span><span>Before</span><span>After</span></div><div v-for="l in linesOf(c)" :key="l.track + l.key + l.before" class="row g-ba"><span class="t2 ell">{{ l.track }}</span><span class="mono ell tag">{{ l.key }}</span><span class="t2 ell">{{ l.before || 'Empty' }}</span><span class="ell bold">{{ l.after || 'Empty' }}</span></div></template>
          </div>
        </template>
        <div v-if="history.next !== null" class="pad"><ScrollMore :load="history.more" :count="history.changes.length" /></div>
      </div>

      <div v-if="downloads.length" class="rows" :role="phone ? undefined : 'table'" aria-label="Download">
        <div class="lib-h flat"><span>Download</span></div>
        <template v-for="d in downloads" :key="d.id">
          <RouterLink v-if="phone" class="row ah-prow" :to="`/downloads/${d.id}`"><span class="two"><span class="ttl"><span class="ell">Downloaded from {{ sources.name(d.source) }}</span></span><span class="sub ell"><span class="by">By {{ d.author || 'Unknown' }}</span> · {{ ago(downloadedAt(d), now) }}</span></span><span class="lib-q"><span class="pill" :class="d.status === 'running' ? 'run' : d.status">{{ downloadResultWord(d) }}</span><span v-if="d.format" class="sub num">{{ sources.formatLabel(d.source, d.format) }}</span></span></RouterLink>
          <div v-else class="row g-ah" role="row">
            <span role="cell" class="t2 num sm"><LibTip :note="longDate(downloadedAt(d))">{{ ago(downloadedAt(d), now) }}</LibTip></span>
            <span role="cell" class="two"><span class="ttl"><span class="ell">Downloaded from {{ sources.name(d.source) }}</span></span><span class="sub ell"><span class="by">By {{ d.author || 'Unknown' }}</span><template v-if="d.format"> · {{ sources.formatLabel(d.source, d.format) }}</template></span></span>
            <span role="cell"></span><span role="cell"><span class="pill" :class="d.status === 'running' ? 'run' : d.status">{{ downloadResultWord(d) }}</span></span>
            <RouterLink class="key sm r" :to="`/downloads/${d.id}`">Open</RouterLink>
          </div>
        </template>
      </div>
    </div>
  </section>
</template>

<style scoped>
.rs .list { flex: 1; min-height: 0; overflow-y: auto; scrollbar-width: thin; }
.rs .ask { margin: 12px; align-items: center; } .rs .top { border-top: 0; } .rs .tag { font-size: 12.5px; }
.rs .conflict, .rs .del-err, .rs .ah-note { padding: 8px 14px; border-bottom: 1px solid var(--line); }
.rs .origin { padding: 6px 14px; border-bottom: 1px solid var(--line); }
.rs .g-del { display: grid; grid-template-columns: 96px minmax(0, 1fr); gap: 12px; align-items: center; min-height: 34px; padding: 4px 14px; font-size: 13px; }
.rs .ah-prow { grid-template-columns: minmax(0, 1fr) auto; width: 100%; margin: 0; border: 0; border-bottom: 1px solid var(--line); border-radius: 0; background: none; color: inherit; font: inherit; text-align: left; text-decoration: none; cursor: pointer; }
.rs .ah-prow.cur { background: var(--sel); } .rs .ah-prow .lib-q { align-items: flex-end; gap: 4px; }
.rs .ah-pline { display: grid; grid-template-columns: 52px minmax(0, 1fr); gap: 2px 8px; padding: 8px 14px; border-bottom: 1px solid var(--line); font-size: 14px; }
.rs .ah-pline span { overflow-wrap: anywhere; } .rs .ah-pline .mono { grid-column: 1 / -1; font-size: 12.5px; }
</style>
