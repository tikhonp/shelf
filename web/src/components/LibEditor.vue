<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { errorText, get } from '../api/client'
import type { LibraryIssue, Suggestion } from '../api/types'
import { usePhone } from '../lib/async'
import { count } from '../lib/format'
import { issueNote, scopeNote } from '../lib/notes'
import { libraryTape } from '../lib/quality'
import { sourceWords } from '../lib/source'
import { currentValues, fieldView, isGuide, issueDetail, issueName, keyTarget, knownField, mainFields, offersFor, tagKey, tagRows, type MainField, type TagRow } from '../lib/tags'
import { useDownloads } from '../stores/downloads'
import { useEditor } from '../stores/editor'
import { useHelp } from '../stores/help'
import { libraryQuery, useLibrary } from '../stores/library'
import AlbumProposals from './AlbumProposals.vue'
import Cover from './Cover.vue'
import Icon from './Icon.vue'
import LibField from './LibField.vue'
import LibSaveBar from './LibSaveBar.vue'
import LibSug from './LibSug.vue'
import LibTip from './LibTip.vue'
import LibTracks from './LibTracks.vue'
import Modal from './Modal.vue'

defineProps<{ view?: 'album' | 'issues' }>()
defineEmits<{ close: []; cover: []; history: [] }>()
const phone = usePhone(), editor = useEditor(), downloads = useDownloads(), help = useHelp(), library = useLibrary(), route = useRoute(), router = useRouter()
const albumQuery = (extra: Record<string, string> = {}) => libraryQuery(route.query, library.appliedQuery, extra)
const all = ref(false), long = ref<TagRow | null>(null), longText = ref(''), longOffers = ref<Suggestion[]>([]), longErr = ref('')
const known = computed(() => library.knownKeys), adding = ref(false), newKey = ref(''), newValue = ref('')
const resetAdd = () => { adding.value = false; newKey.value = ''; newValue.value = '' }
watch(all, (on) => { if (on) void library.loadKeys(); else resetAdd() })
watch(() => editor.album?.id, () => { resetAdd(); long.value = null })
watch(() => editor.trackId, () => { long.value = null })

let lyricsSeq = 0, lyricsAbort: AbortController | null = null
onBeforeUnmount(() => lyricsAbort?.abort())
watch(long, async (row, _, onCleanup) => {
  lyricsAbort?.abort(); const seq = ++lyricsSeq; longOffers.value = []; longErr.value = ''; if (!row) return
  const albumId = editor.album?.id, trackId = editor.selected?.id, view = fieldView(editor.scope, row.target, editor.stage)
  longText.value = view.values.join('\n')
  if (!row.key.startsWith('LYRICS') || !editor.selected || view.readOnly) return
  const ctrl = (lyricsAbort = new AbortController()), stale = () => seq !== lyricsSeq || ctrl.signal.aborted || !long.value || editor.album?.id !== albumId || editor.selected?.id !== trackId
  onCleanup(() => ctrl.abort())
  try {
    const a = await get<{ suggestions: Suggestion[]; unavailable: { source: string }[] }>(`/api/library/tracks/${editor.selected.id}/suggestions`, ctrl.signal)
    if (!stale()) { longOffers.value = a.suggestions; if (a.unavailable.length) longErr.value = `${a.unavailable[0]!.source} doesn't answer.` }
  } catch (err) { if (!stale()) longErr.value = errorText(err) }
})
const longReadOnly = computed(() => !long.value || (!!long.value.perTrack && !editor.selected) || fieldView(editor.scope, long.value.target, editor.stage).readOnly)
const longTitle = computed(() => (long.value?.key.startsWith('LYRICS') ? 'Lyrics' : long.value?.key ?? ''))
const longWhere = computed(() => (editor.selected ? `Track ${String(editor.selected.track).padStart(2, '0')}, ${editor.selected.title}` : `All ${editor.scope.length} tracks`))
const longNotes = computed(() => (long.value ? (editor.suggestions?.notes ?? []).filter((n) => long.value!.fields.includes(n.field) && (!n.track || n.track === editor.trackId)) : []))
const sugLines = (s: Suggestion) => (s.values?.[0] ?? '').split('\n').length
const doneLong = () => { if (long.value && !longReadOnly.value) editor.edit(long.value.target, longText.value === '' ? [] : [longText.value]); long.value = null }

const url = computed(() => (editor.cover?.delete ? '' : (editor.cover?.preview ?? editor.coverUrl)))
const issues = computed(() => (editor.album?.issues ?? []).filter((i) => !isGuide(i.kind)))
const coverIssue = (i: LibraryIssue) => i.kind === 'no_cover' || i.kind === 'bad_cover'
const scopeWords = computed(() => (editor.selected ? `TRACK ${String(editor.selected.track).padStart(2, '0')} ONLY` : `ALL ${editor.readable.length} TRACKS`))
const mainRow = (f: MainField): TagRow => ({ key: f.label, group: 'standard', target: f.field, fields: [f.field], perTrack: !!f.perTrack, multi: !!f.multi, custom: false })
const proposed = computed(() => (editor.suggestions?.album ?? []).filter((s) => s.proposal).map((s) => s.field))
const allRows = computed(() => (all.value ? tagRows(editor.scope, editor.stage, known.value, proposed.value) : []))
const standard = computed(() => allRows.value.filter((r) => r.group === 'standard')), extended = computed(() => allRows.value.filter((r) => r.group === 'extended'))
function addTag() {
  const key = tagKey(newKey.value); if (!key) return
  const field = knownField(known.value, key)?.name, row = allRows.value.find((r) => r.key === key) ?? allRows.value.find((r) => field && r.target === field), target = row?.target ?? field ?? keyTarget(key)
  if (newValue.value !== '' || editor.scope.every((t) => currentValues(t, target, editor.stage).length === 0)) editor.edit(target, [newValue.value])
  newKey.value = ''; newValue.value = ''; adding.value = false
}
const fView = (f: MainField) => fieldView(editor.scope, f.field, editor.stage), shown = (f: MainField) => { const v = fView(f); return v.mixed ? 'Mixed' : v.values.join(', ') || 'Empty' }
const locked = (f: MainField) => !!f.perTrack && !editor.selected, best = (f: MainField) => offersFor(editor.suggestions, f.field, editor.trackId, locked(f), fView(f), !!f.multi).shown[0], flagOn = (f: MainField) => fView(f).values[0] === '1'
defineExpose({ toggleAll: () => (all.value = !all.value) })
</script>

<template>
  <section v-if="phone && view === 'issues'" class="win" aria-labelledby="li-t">
    <div class="tb"><button type="button" class="wbtn" aria-label="Back to the album" @click="router.push({ query: albumQuery() })"><Icon name="back" /></button><h1 id="li-t">Issues</h1><span class="stripes"></span></div>
    <div v-if="editor.album" class="vscroll">
      <div class="iss-head"><Cover :url="editor.coverUrl" :size="46" /><div class="two"><span class="ttl"><span class="ell">{{ editor.album.title }}</span></span><span class="sub ell">{{ editor.album.artist }}</span></div></div>
      <section v-for="i in issues" :key="i.kind" class="smod">
        <div class="smod-h"><span class="led iss"></span><h2 class="iss-name">{{ issueName(i.kind) }}</h2><button v-if="issueNote(i.kind)" type="button" class="wbtn q" :aria-label="`Why this matters: ${issueName(i.kind)}`" :aria-pressed="help.note?.title === issueName(i.kind)" @click="help.note = { title: issueName(i.kind), text: issueNote(i.kind) }">?</button></div>
        <p class="t2">{{ issueDetail(i) }}</p>
        <div class="smod-keys"><button v-if="coverIssue(i)" type="button" class="key" @click="$emit('cover')">{{ i.kind === 'bad_cover' ? 'Repair' : 'Cover' }}</button><button v-else-if="editor.fixable(i)" type="button" class="key" @click="editor.applyFix(i)">Fix</button></div>
      </section>
    </div>
  </section>

  <section v-else class="win" :aria-labelledby="phone ? 'la-t' : 'ld-e'">
    <div class="tb" :class="{ 'album-tb': phone }">
      <template v-if="phone"><button type="button" class="wbtn" aria-label="Back to the list" @click="router.push({ name: 'library', query: albumQuery() })"><Icon name="back" /></button><h1 id="la-t">Album</h1><span class="stripes"></span><button v-if="editor.album" type="button" class="wbtn txt" @click="router.push({ query: albumQuery({ view: 'history' }) })">History</button><button v-if="editor.album" type="button" class="wbtn txt" :disabled="!!editor.saving || !!editor.deleting" @click="editor.remove()">Delete</button><button type="button" class="wbtn q" aria-label="Note on this page" :aria-pressed="!!help.note" @click="help.note = help.note ? null : { title: 'Album', text: scopeNote }">?</button></template>
      <template v-else><h2 id="ld-e">Editor</h2><span class="stripes"></span><button type="button" class="rocker mini" role="switch" :aria-checked="all" @click="all = !all"><span class="rk" aria-hidden="true"><span class="rk-case"><span class="rk-paddle"></span></span></span><span class="rk-name">All fields</span></button><button type="button" class="wbtn txt" aria-pressed="false" @click="$emit('history')">History</button><button v-if="editor.album" type="button" class="wbtn txt" :disabled="!!editor.saving || !!editor.deleting" @click="editor.remove()">Delete</button><button type="button" class="wbtn" aria-label="Close the editor" @click="$emit('close')"><Icon name="close" /></button></template>
    </div>

    <div v-if="editor.loading" class="col g12 pad" aria-busy="true"><div class="lcd row-lcd tight"><span class="led run blink"></span><span class="lcd-l">READING FILES</span></div><span class="sr">Loading the album</span><div class="line g12"><span class="sk sk-art"></span><span class="col g8 grow"><span class="sk sk-wide"></span><span class="sk sk-mid"></span></span></div><span class="sk sk-tall"></span><span class="sk sk-tall"></span><span class="sk sk-tall"></span></div>
    <p v-else-if="editor.error" class="bad-text pad" role="alert">{{ editor.error }}</p>

    <template v-else-if="editor.album">
      <div v-if="!phone" class="lib-head">
        <button type="button" class="lib-cover" aria-label="Open the cover" title="Cover" @click="$emit('cover')"><Cover :url="url" :size="84" /></button>
        <div class="two grow head-t">
          <h3>{{ editor.album.title }}</h3><span class="sub by">{{ editor.album.artist }}</span>
          <span class="q"><span class="stk" :class="libraryTape(editor.album.quality).cls">{{ libraryTape(editor.album.quality).text }}</span></span>
          <p v-if="editor.album.source.id || downloads.enabled" class="sub lib-from"><span>{{ sourceWords(editor.album.source) }}</span><span v-if="editor.album.source.recorded" class="ell" :title="editor.album.source.recorded">Recorded in {{ editor.album.source.recorded }}</span><RouterLink v-if="downloads.enabled && editor.album.source.by === 'download' && editor.album.source.download_id" :to="`/downloads/${editor.album.source.download_id}`">Download {{ editor.album.source.download_id }}</RouterLink><a v-if="editor.album.source.link" :href="editor.album.source.link" target="_blank" rel="noreferrer">Open on {{ editor.album.source.name }}</a></p>
        </div>
      </div>
      <div v-if="!phone" class="scope"><div class="lcd lib-scope"><span class="lcd-l ell"><LibTip title="Which tracks" :note="scopeNote">{{ scopeWords }}</LibTip></span></div></div>

      <div class="vscroll">
        <template v-if="phone">
          <div class="phead">
            <button type="button" class="lib-cover" aria-label="Open the cover" @click="$emit('cover')"><Cover :url="url" :size="84" /></button>
            <div class="two head-t">
              <h2>{{ editor.album.title }}</h2><span class="sub by">{{ editor.album.artist }}</span>
              <span class="q"><span class="stk" :class="libraryTape(editor.album.quality).cls">{{ libraryTape(editor.album.quality).text }}</span></span>
              <p v-if="editor.album.source.id || downloads.enabled" class="sub lib-from"><span>{{ sourceWords(editor.album.source) }}</span><span v-if="editor.album.source.recorded" class="ell" :title="editor.album.source.recorded">Recorded in {{ editor.album.source.recorded }}</span><RouterLink v-if="downloads.enabled && editor.album.source.by === 'download' && editor.album.source.download_id" :to="`/downloads/${editor.album.source.download_id}`">Download {{ editor.album.source.download_id }}</RouterLink><a v-if="editor.album.source.link" :href="editor.album.source.link" target="_blank" rel="noreferrer">Open on {{ editor.album.source.name }}</a></p>
            </div>
          </div>
          <button v-if="issues.length" type="button" class="lib-irow gap" @click="router.push({ query: albumQuery({ view: 'issues' }) })"><span class="led iss"></span><span>{{ count(issues.length, 'issue') }}</span><Icon name="next" /></button>
        </template>
        <AlbumProposals :album-id="editor.album.id" />
        <div v-for="u in editor.suggestions?.unavailable ?? []" :key="u.source" class="note note-gap"><span class="led warn"></span><span class="bold grow">{{ u.message || `${u.source} doesn't answer` }}</span></div>
        <div v-if="editor.suggestions?.anchor?.reason" class="note note-gap"><span class="led warn"></span><div class="two grow"><span class="bold">{{ editor.suggestions.anchor.title }} doesn't match this album</span><span class="sub">{{ editor.suggestions.anchor.reason }}</span></div></div>
        <div v-if="editor.suggestError" class="note note-gap"><span class="led warn"></span><div class="two grow"><span class="bold">Suggestions are unavailable</span><span class="sub">{{ editor.suggestError }}</span></div></div>

        <template v-if="phone">
          <div class="lcd lib-scope"><span class="lcd-l ell">{{ scopeWords }}</span></div>
          <div v-for="f in mainFields" :key="f.field" class="pf">
            <button v-if="f.flag" type="button" class="pf-flag rocker" :class="{ mixed: fView(f).mixed }" role="switch" :aria-checked="flagOn(f)" :aria-label="f.label" @click="editor.edit(f.field, flagOn(f) ? [] : ['1'])"><span class="two"><span class="pf-l"><span v-if="fView(f).staged" class="led stg" role="img" aria-label="Staged"></span>{{ f.label }}</span><span class="pf-v" :class="{ none: fView(f).mixed }">{{ fView(f).mixed ? 'Mixed' : flagOn(f) ? 'On' : 'Off' }}</span></span><span class="rk" aria-hidden="true">ON<span class="rk-case"><span class="rk-paddle"></span></span>OFF</span></button>
            <div v-else-if="locked(f)" class="pf-open still"><span class="two"><span class="pf-l">{{ f.label }}</span><span class="pf-v none">{{ shown(f) }}</span></span><Icon name="lock" /></div>
            <button v-else type="button" class="pf-open" :aria-label="`Edit ${f.label}, now ${shown(f)}`" @click="router.push({ query: albumQuery({ field: f.field }) })"><span class="two"><span class="pf-l"><span v-if="fView(f).staged" class="led stg" role="img" aria-label="Staged"></span>{{ f.label }}</span><span class="pf-v" :class="{ none: fView(f).mixed || !fView(f).values.length }">{{ shown(f) }}</span></span><Icon name="next" /></button>
            <p v-if="editor.refusedOn(f.field)" class="lf-note refused" role="alert"><span class="led bad" aria-hidden="true"></span><span>Not saved: {{ editor.refusedOn(f.field) }}</span></p>
            <div v-if="best(f)" class="sugs"><LibSug :s="best(f)!" @use="editor.take(best(f)!, !!f.multi)" /></div>
          </div>
          <div class="lib-h flat ph-trks"><span>Tracks</span></div>
          <LibTracks />
        </template>
        <div v-else-if="all" class="lib-fields">
          <div class="lib-h"><span>Standard</span><span class="low">{{ known ? 'Navidrome reads these' : "Couldn't load the keys Navidrome reads" }}</span></div>
          <LibField v-for="r in standard" :key="r.key" :row="r" @long="long = r" />
          <div class="lib-h"><span>Extended</span><span class="low">Navidrome ignores these</span></div>
          <LibField v-for="r in extended" :key="r.key" :row="r" @long="long = r" />
          <form v-if="adding" class="lf tagrow" @submit.prevent="addTag"><input v-model="newKey" class="lib-in" placeholder="KEY" aria-label="New field's key" /><div class="lf-c"><input v-model="newValue" class="lib-in" placeholder="Value" aria-label="New field's value" /><span class="lf-adds"><button type="submit" class="lf-add" :disabled="!tagKey(newKey)"><Icon name="check" size="s" />Add</button><button type="button" class="lf-add" @click="adding = false">Cancel</button></span></div></form>
          <div v-else class="add"><button type="button" class="lf-add" @click="adding = true"><Icon name="plus" size="s" />Add field</button></div>
        </div>
        <template v-else>
          <template v-if="issues.length">
            <div class="lib-h"><span>{{ count(issues.length, 'issue') }}</span></div>
            <div v-for="i in issues" :key="i.kind" class="lib-iss">
              <span class="led iss" role="img" aria-label="Open issue"></span>
              <span class="two"><span class="ttl"><LibTip :title="issueName(i.kind)" :note="issueNote(i.kind)">{{ issueName(i.kind) }}</LibTip></span><span class="sub">{{ issueDetail(i) }}</span></span>
              <button v-if="coverIssue(i)" type="button" class="key sm" @click="$emit('cover')">{{ i.kind === 'bad_cover' ? 'Repair' : 'Cover' }}</button>
              <button v-else-if="editor.fixable(i)" type="button" class="key sm" @click="editor.applyFix(i)">Fix</button>
            </div>
          </template>
          <div class="lib-fields"><LibField v-for="f in mainFields" :key="f.field" :f="f" @long="long = mainRow(f)" /></div>
        </template>
      </div>
      <LibSaveBar v-if="!phone" />
    </template>

    <Modal v-if="long" :title="longTitle" max-width="680px" @close="long = null">
      <div class="col g14 ask-body">
        <p class="t2">{{ longWhere }}</p>
        <label><span class="sr">{{ longTitle }}</span><textarea v-model="longText" class="lib-ta" :readonly="longReadOnly"></textarea></label>
        <p v-if="longReadOnly" class="lf-note"><Icon name="note" /><span>Shelf can't change this tag in this file.</span></p>
        <p v-for="n in longNotes" :key="n.message" class="lf-note"><Icon name="note" /><span>{{ n.message }}</span></p>
        <p v-if="longErr" class="t2 sm">{{ longErr }}</p>
        <div v-if="longOffers.length && !longReadOnly" class="sugs"><button v-for="s in longOffers" :key="s.source + sugLines(s)" type="button" class="sug" :aria-label="`Use the ${sugLines(s)} lines from ${s.source}, ${s.confidence}%`" @click="longText = s.values?.[0] ?? ''"><span class="sug-v">{{ sugLines(s) }} lines</span><span class="sug-s">{{ s.source }}</span><span class="sug-p">{{ s.confidence }}%</span></button></div>
      </div>
      <div class="ask-keys">
        <button v-if="longReadOnly" type="button" class="key" @click="long = null">Close</button>
        <template v-else><button type="button" class="key" @click="long = null">Cancel</button><button type="button" class="key sun" @click="doneLong">Done</button></template>
      </div>
    </Modal>
  </section>
</template>

<style scoped>
.rs .scope { flex: none; padding: 10px 14px; } .rs .phead { display: flex; align-items: center; gap: 14px; padding: 14px 12px; }
.rs .iss-head { display: flex; align-items: center; gap: 12px; padding: 12px; border-bottom: 1px solid var(--ink); }
.rs .head-t { gap: 3px; } .rs .head-t :is(h2, h3) { font-size: 19px; font-weight: 700; line-height: 1.2; } .rs .by { font-size: 14px; } .rs .q { margin-top: 5px; }
.rs .lib-from { display: flex; flex-wrap: wrap; gap: 2px 10px; min-width: 0; margin-top: 4px; font-size: 13px; } .rs .lib-from a { color: inherit; text-decoration: underline; text-underline-offset: 2px; }
.rs .gap { margin-bottom: 10px; } .rs .note-gap { margin: 12px; align-items: center; } .rs .still { cursor: default; }
.rs :is(.pf-open, .pf-flag) .two { gap: 2px; } .rs .ph-trks { margin-top: 10px; border-top: 1px solid var(--ink); }
.rs .add { padding: 8px 14px 12px; } .rs .iss-name { white-space: normal; font-size: 15px; letter-spacing: .06em; line-height: 1.2; }
.rs .sk-art { width: 72px; height: 72px; } .rs .sk-wide { width: 80%; } .rs .sk-mid { width: 55%; } .rs .sk-tall { height: 36px; }
@media (max-width: 400px) { .rs .tb.album-tb { gap: 6px; } .rs .tb.album-tb .stripes { display: none; } .rs .tb.album-tb #la-t { margin-right: auto; } }
@media (max-width: 340px) { .rs .tb.album-tb #la-t { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); white-space: nowrap; } .rs .tb.album-tb .stripes + * { margin-left: auto; } }
</style>
