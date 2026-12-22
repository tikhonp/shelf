<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import { RouterLink, useRouter } from 'vue-router'
import type { Acceptance, Evidence } from '../api/agents'
import { useMinute } from '../lib/async'
import { albumCoverUrl } from '../lib/covers'
import { ago, count } from '../lib/format'
import { eventLine, fieldGroup, fieldGroups, opName, stateClass, stateWord } from '../lib/inbox'
import { matchKey } from '../lib/keys'
import { inboxNotes, reviewNote } from '../lib/notes'
import { fieldLabel } from '../lib/tags'
import { useHelp } from '../stores/help'
import { held, ordered, selectable, useInbox } from '../stores/inbox'
import Cover from './Cover.vue'
import Icon from './Icon.vue'
import InboxAcceptance from './InboxAcceptance.vue'
import InboxBar from './InboxBar.vue'
import InboxDiff from './InboxDiff.vue'
import InboxGroup from './InboxGroup.vue'
import LibTip from './LibTip.vue'

const props = defineProps<{ phone?: boolean }>()
defineEmits<{ close: [] }>()
const inbox = useInbox(), help = useHelp(), now = useMinute(), router = useRouter(), tip = (note: string) => (props.phone ? '' : note), d = computed(() => inbox.detail)
const tabs = [{ id: 'fields', label: 'Fields' }, { id: 'brief', label: 'Brief' }, { id: 'files', label: 'Files' }, { id: 'talkback', label: 'Talkback' }] as const
type Tab = typeof tabs[number]['id']
const tab = ref<Tab>('fields'), body = ref<HTMLElement>(), tabBar = ref<HTMLElement>(), heading = ref<HTMLElement>(), bar = ref<InstanceType<typeof InboxBar>>(), replyEl = ref<HTMLTextAreaElement>()
const keepPinned = ref(false), fileChoice = ref<number | 'planned'>(), folded = ref<Partial<Record<keyof typeof fieldGroups, boolean>>>({ ids: true })

watch(() => d.value?.id, () => (keepPinned.value = false))
watch(tabBar, (el, _, onCleanup) => {
  if (!el) return
  const measure = () => body.value?.style.setProperty('--ib-tabs-height', `${el.offsetHeight}px`)
  measure(); if (typeof ResizeObserver !== 'undefined') { const o = new ResizeObserver(measure); o.observe(el); onCleanup(() => o.disconnect()) }
}, { flush: 'post' })

const onBodyScroll = () => { if (keepPinned.value && (body.value?.scrollTop ?? 0) <= 0) keepPinned.value = false }
function chooseTab(next: Tab, focus = false) {
  const scroller = body.value, bar = tabBar.value, pinned = !!(scroller?.scrollTop && bar && bar.getBoundingClientRect().top <= scroller.getBoundingClientRect().top + 1), changed = tab.value !== next
  if (changed) keepPinned.value = pinned; tab.value = next
  void nextTick(() => {
    if (changed && scroller && bar) { scroller.scrollTop = 0; if (pinned) scroller.scrollTop = bar.getBoundingClientRect().top - scroller.getBoundingClientRect().top }
    if (focus) bar?.querySelector<HTMLElement>(`#tab-${next}`)?.focus({ preventScroll: true })
  })
}
function tabKey(e: KeyboardEvent, i: number) {
  if (e.shiftKey || e.ctrlKey || e.metaKey || e.altKey) return
  const n = tabs.length, next = { ArrowRight: (i + 1) % n, ArrowLeft: (i + n - 1) % n, Home: 0, End: n - 1 }[e.key]
  if (next !== undefined) { e.preventDefault(); chooseTab(tabs[next]!.id, true) }
}
const openFiles = (acceptanceId?: number, focus = true) => { fileChoice.value = acceptanceId ?? 'planned'; chooseTab('files', focus) }
const focusHeading = (scroll = false) => { if (scroll) heading.value?.closest('.ib-detail')?.scrollIntoView?.({ block: 'start' }); heading.value?.focus({ preventScroll: scroll }) }
const toggleAllFields = () => { if (!eligible.value.length) return false; inbox.selectAll(inbox.shown.length < eligible.value.length); return true }
const toggleFold = () => { if (tab.value !== 'fields' || !groups.value.length) return false; foldAll(); return true }
const focusReply = () => { chooseTab('talkback'); void nextTick(() => replyEl.value?.focus()); return true }
const openAlbum = () => { if (!albumId.value) return false; void router.push(`/library/${albumId.value}`); return true }
const acceptProposal = () => (!inbox.declining && inbox.canAccept ? (void bar.value?.accept(), true) : false)
const openDecline = () => (!inbox.declining ? !!bar.value?.openDecline() : false)
const cancelDecline = () => !!bar.value?.cancelDecline(true)
const saveValues = () => !!bar.value?.saveValues()
const discardValues = () => !!bar.value?.discardValues()
defineExpose({ openFiles, focusHeading, chooseTab, toggleAllFields, toggleFold, focusReply, openAlbum, accept: acceptProposal, openDecline, cancelDecline, saveValues, discardValues })

const albumId = computed(() => d.value?.album.current_id ?? 0), cover = computed(() => albumCoverUrl(albumId.value, d.value?.album.cover_v))
const head = computed(() => d.value?.revisions.find((r) => r.revision === d.value?.head))
const hasPending = computed(() => (d.value?.summary.pending ?? 0) > 0 && d.value?.state !== 'withdrawn')
const ops = computed(() => (d.value ? ordered(d.value.current.ops).filter((o) => !held(d.value!, o.id)) : []))
const hidden = computed(() => (d.value ? d.value.current.ops.filter((o) => held(d.value!, o.id)).length : 0))
const name = (id: string) => opName(d.value?.current.ops ?? [], id, d.value?.ops)
const superseded = computed(() => d.value?.ops.filter((o) => !d.value!.current.ops.some((c) => c.id === o.id)) ?? [])
const groups = computed(() => Object.entries(fieldGroups).flatMap(([id, label]) => { const m = ops.value.filter((op) => fieldGroup(op) === id); return m.length ? [{ id: id as keyof typeof fieldGroups, label, ops: m }] : [] }))
const eligible = computed(() => ops.value.filter((op) => d.value && selectable(d.value, op.id)))
const anyFolded = computed(() => groups.value.some((g) => folded.value[g.id]))
const foldAll = () => (folded.value = Object.fromEntries(groups.value.map((g) => [g.id, !anyFolded.value])))

async function reveal(id: string) {
  const op = ops.value.find((o) => o.id === id); if (!op) return
  folded.value[fieldGroup(op)] = false; await nextTick()
  const row = body.value?.querySelector<HTMLElement>(`[data-op="${id}"]`), btn = row?.querySelector<HTMLElement>('.ib-label')
  if (btn?.getAttribute('aria-expanded') === 'false') btn.click()
  await nextTick(); btn?.focus({ preventScroll: true }); row?.scrollIntoView?.({ block: 'start' })
}

const byLine = computed(() => (d.value ? `${d.value.connection.name}${head.value ? ` · ${ago(head.value.created_at, now.value)}` : ''} · ` : ''))
const editedBy = computed(() => (head.value && head.value.author !== d.value?.connection.name ? `, edited by ${head.value.author}` : ''))
const toggleNote = () => (help.note = help.note ? null : { title: 'Review', text: reviewNote(d.value?.current.confidence, ops.value.some((op) => op.requires?.length)) })

const partialAcceptance = (a: Acceptance) => !!a.preview && !a.via_save && a.outcome.state === 'partial'
const hasStoredPreview = (a: Acceptance) => !!a.preview && (a.via_save || a.outcome.state === 'done' || a.outcome.state === 'partial')
const records = computed(() => d.value?.acceptances.filter((a) => hasStoredPreview(a) || a.id === fileChoice.value).slice().reverse() ?? [])
const activeFileChoice = computed(() => (inbox.reviewRequired ? 'planned' : fileChoice.value ?? (eligible.value.length || !records.value.length ? 'planned' : records.value[0]!.id)))
const record = computed(() => d.value?.acceptances.find((a) => a.id === activeFileChoice.value))
const filePreview = computed(() => (record.value ? (hasStoredPreview(record.value) ? record.value.preview : null) : inbox.preview))
const filesTitle = computed(() => (!record.value ? 'What Accept would write' : record.value.via_save ? 'Proposal fields written by Save' : partialAcceptance(record.value) ? 'Planned for this acceptance' : 'What Accept wrote'))
const filesNote = computed(() => (record.value ? `Revision ${record.value.revision} · ${ago(record.value.created_at, now.value)}` : `Saved revision ${d.value?.head}`))
const acceptanceEvents = computed(() => new Map(d.value?.events.filter((e) => e.kind === 'accepted').map((e) => [e.acceptance_id ?? Number(e.data?.acceptance_id), e.id])))
const thread = computed(() => (d.value?.events ?? []).map((event) => ({ event, acceptance: d.value?.acceptances.find((a) => acceptanceEvents.value.get(a.id) === event.id) })))
const otherAcceptances = computed(() => d.value?.acceptances.filter((a) => !acceptanceEvents.value.has(a.id)) ?? [])
watch(() => [...inbox.selected].sort().join(','), () => (fileChoice.value = undefined))

const cascadeText = computed(() => {
  const c = inbox.cascade; if (!c) return ''
  const moved = c.moved.map(name).join(', '), one = c.moved.length === 1
  return c.on ? `${name(c.op)} needs ${moved}, so ${one ? 'it' : 'they'} switched on too.` : `${moved} ${one ? 'goes' : 'go'} with ${name(c.op)}, so ${one ? 'it' : 'they'} switched off too.`
})
const kinds: Record<string, string> = { suggestion: 'Suggestion', memory: 'Memory', change: 'Change', event: 'Event', note: 'Note', link: 'Link' }
const tapeValue = (e: Evidence) => e.text || e.url || [
  typeof e.field === 'string' && e.field ? fieldLabel(e.field) : '', typeof e.key === 'string' ? e.key : '', typeof e.anchor === 'string' ? e.anchor : '',
  typeof e.change === 'number' && e.change > 0 ? `Change ${e.change}` : '', typeof e.event === 'number' && e.event > 0 ? `Event ${e.event}` : '',
].filter(Boolean).join(' · ') || kinds[e.kind] || e.kind
const tapeSource = (e: Evidence) => (typeof e.source === 'string' && e.source ? e.source : kinds[e.kind] ?? e.kind)
const href = (e: Evidence) => (e.kind === 'link' && typeof e.url === 'string' && /^https?:\/\//i.test(e.url) ? e.url : '')

const askBlocked = computed(() => inbox.replyAsking && !hasPending.value)
watch(hasPending, (p) => { if (!p && inbox.replyAsking && !inbox.replyDraft.trim()) inbox.replyAsking = false })
async function send() {
  const sent = inbox.replyDraft, sentAsking = inbox.replyAsking, pid = d.value?.id
  if (!sent.trim() || inbox.busy || askBlocked.value) return
  if (!(await (hasPending.value && sentAsking ? inbox.requestChanges(sent) : inbox.comment(sent))) || d.value?.id !== pid) return
  if (inbox.replyDraft === sent) { inbox.replyDraft = ''; if (inbox.replyAsking === sentAsking) inbox.replyAsking = false }
  else if (inbox.replyDraft.startsWith(sent)) inbox.replyDraft = inbox.replyDraft.slice(sent.length).trimStart()
}
const sendAsComment = () => { inbox.replyAsking = false; return send() }
const replyKey = (e: KeyboardEvent) => { if (matchKey(e, { key: 'Enter', mod: true, inInput: true })) { e.preventDefault(); void send() } }
</script>

<template>
  <section class="win ib-detail" aria-labelledby="ibd-h">
    <div class="tb">
      <button v-if="phone" type="button" class="wbtn" aria-label="Back to the inbox" @click="$emit('close')"><Icon name="back" /></button>
      <h2 id="ibd-h" ref="heading" tabindex="-1" class="ell">{{ d?.album.title ?? 'Proposal' }}</h2><span class="stripes"></span>
      <RouterLink v-if="albumId" class="wbtn txt" :to="`/library/${albumId}`"><LibTip title="Open album" :note="tip(inboxNotes.openAlbum)">Open album</LibTip></RouterLink>
      <button v-if="phone && d" type="button" class="wbtn q" aria-label="Note on this page" :aria-pressed="!!help.note" @click="toggleNote">?</button>
      <button v-if="!phone" type="button" class="wbtn" aria-label="Close the proposal" @click="$emit('close')"><Icon name="close" /></button>
    </div>
    <p v-if="inbox.detailLoading && !d" class="t2 pad" role="status">Loading the proposal...</p>
    <div v-if="inbox.detailError" class="pad col g8 ib-detail-err" role="alert">
      <p :class="inbox.detailMissing ? 't2' : 'bad-text'">{{ inbox.detailError }}</p>
      <div v-if="!inbox.detailMissing" class="line g8"><button type="button" class="key sm" :disabled="inbox.detailRefreshing" @click="inbox.loadDetail()">Retry</button></div>
    </div>
    <div v-if="d" ref="body" class="vscroll ib-body" :class="{ 'ib-keep-pinned': keepPinned }" @scroll="onBodyScroll">
      <header class="ib-head pad">
        <Cover :url="cover" :size="phone ? 64 : 84" />
        <div class="col g4 grow">
          <h3 class="ib-title clamp2">{{ d.current.title }}</h3>
          <p class="t2 sm">{{ byLine }}<LibTip title="Revision" :note="tip(inboxNotes.revision)">revision {{ d.head }}</LibTip>{{ editedBy }}</p>
          <p class="t2 sm mono ell" :title="d.album.folder">{{ d.album.folder }}</p>
          <div v-if="d.state !== 'pending' || d.changes_requested" class="line g8"><span class="pill" :class="stateClass(d.state, d.changes_requested)">{{ stateWord(d) }}</span></div>
        </div>
        <div v-if="d.current.confidence != null" class="lcd ib-conf" role="img" :aria-label="`Confidence ${d.current.confidence}%`"><span class="lcd-l">SURE</span><span class="lcd-big num"><LibTip title="Confidence" :note="tip(inboxNotes.confidence)">{{ d.current.confidence }}%</LibTip></span></div>
      </header>
      <div ref="tabBar" class="ib-sec ib-tabs">
        <div class="segk" :class="{ block: phone }" role="tablist" aria-label="Proposal">
          <button v-for="(t, i) in tabs" :id="`tab-${t.id}`" :key="t.id" type="button" role="tab" :aria-controls="`panel-${t.id}`" :aria-selected="tab === t.id" :tabindex="tab === t.id ? 0 : -1" @click="chooseTab(t.id)" @keydown="tabKey($event, i)">{{ t.label }}<span v-if="t.id === 'files' && inbox.reviewRequired" class="led stg" role="img" aria-label="Updated preview"></span></button>
        </div>
        <div v-if="!phone && tab === 'fields'" class="line g12 sm wrap ib-tools">
          <span v-if="eligible.length" class="t2">{{ inbox.shown.length }} of {{ eligible.length }} on</span>
          <button v-if="eligible.length" type="button" class="link sm" @click="inbox.selectAll(true)">All on</button>
          <button v-if="eligible.length" type="button" class="link sm" @click="inbox.selectAll(false)">All off</button>
          <button v-if="groups.length" type="button" class="link sm" @click="foldAll">{{ anyFolded ? 'Expand groups' : 'Collapse groups' }}</button>
        </div>
      </div>
      <div v-if="tab !== 'brief'" class="note ib-why ib-why-summary col g8" role="note" aria-label="The agent's explanation">
        <p class="ib-reason clamp2">{{ d.current.reason }}</p>
        <p v-if="d.current.uncertainties" class="t2 clamp2"><strong>Not sure</strong> · {{ d.current.uncertainties }}</p>
        <button type="button" class="link sm ib-self" @click="chooseTab('brief', true)">Read the brief<template v-if="d.current.evidence.length"> and {{ count(d.current.evidence.length, 'evidence item') }}</template></button>
      </div>
      <div v-show="tab === 'fields'" id="panel-fields" role="tabpanel" aria-labelledby="tab-fields">
        <div v-if="phone && eligible.length" class="line g12 sm ib-phone-tools"><span class="t2 grow">{{ inbox.shown.length }} of {{ eligible.length }} on</span><button type="button" class="link sm" @click="inbox.selectAll(true)">All on</button><button type="button" class="link sm" @click="inbox.selectAll(false)">All off</button></div>
        <p v-if="cascadeText" class="t2 sm pad ib-moved" role="status">{{ cascadeText }}</p>
        <InboxGroup v-for="group in groups" :key="group.id" v-bind="group" :phone="phone" :folded="!!folded[group.id]" @fold="folded[group.id] = !folded[group.id]" @reveal="reveal" />
        <p v-if="hidden" class="t2 sm pad ib-held">{{ hidden === 1 ? '1 field the files already hold is hidden' : `${hidden} fields the files already hold are hidden` }}. <template v-if="eligible.length">Accept marks {{ hidden === 1 ? 'it' : 'them' }} accepted too.</template><template v-else>Nothing left to write; decline {{ hidden === 1 ? 'it' : 'them' }} to close the proposal without writing.</template></p>
        <p v-if="superseded.length" class="t2 sm pad ib-superseded">Earlier fields no longer in this revision include {{ superseded.map((o) => name(o.id)).join(', ') }}.</p>
      </div>
      <div v-show="tab === 'brief'" id="panel-brief" role="tabpanel" aria-labelledby="tab-brief">
        <div class="pad col g8"><h3 class="ib-title">{{ d.current.title }}</h3><p class="ib-reason">{{ d.current.reason }}</p></div>
        <p v-if="d.current.uncertainties" class="note ib-why ib-reason"><strong><LibTip title="Not sure" :note="tip(inboxNotes.notSure)">Not sure</LibTip></strong> · {{ d.current.uncertainties }}</p>
        <template v-if="d.current.evidence.length">
          <div class="ib-sec"><h3>Evidence</h3></div>
          <div class="ib-tapes pad" aria-label="Evidence"><component :is="href(e) ? 'a' : 'span'" v-for="(e, i) in d.current.evidence" :key="i" class="sug" :class="{ tape: !href(e) }" :href="href(e) || undefined" :target="href(e) ? '_blank' : undefined" :rel="href(e) ? 'noopener noreferrer' : undefined"><span class="sug-v"><LibTip title="Evidence" :note="i === 0 ? tip(inboxNotes.evidence) : ''">{{ tapeValue(e) }}</LibTip></span><span class="sug-s">{{ tapeSource(e) }}<span v-if="href(e)" aria-hidden="true"> ↗</span></span></component></div>
        </template>
        <div class="ib-sec"><h3>About this proposal</h3></div>
        <dl class="meta pad">
          <dt>Agent</dt><dd>{{ d.connection.name }}</dd><dt>Revision</dt><dd>{{ d.head }}<template v-if="head"> · {{ ago(head.created_at, now) }}{{ editedBy }}</template></dd>
          <template v-if="d.current.confidence != null"><dt>Confidence</dt><dd>{{ d.current.confidence }}%</dd></template>
          <dt>Folder</dt><dd class="mono">{{ d.album.folder }}</dd>
          <template v-if="d.group"><dt>Group</dt><dd>{{ d.group }}. Each album is reviewed and written on its own.</dd></template>
          <template v-if="d.follow_up_of"><dt>Follows up</dt><dd><RouterLink :to="`/inbox/${d.follow_up_of}`">Proposal {{ d.follow_up_of }}</RouterLink></dd></template>
        </dl>
      </div>
      <div v-show="tab === 'files'" id="panel-files" role="tabpanel" aria-labelledby="tab-files">
        <label v-if="records.length && !inbox.reviewRequired" class="pad line g8 wrap ib-sel"><span>Show</span><select :value="activeFileChoice" @change="fileChoice = ($event.target as HTMLSelectElement).value === 'planned' ? 'planned' : Number(($event.target as HTMLSelectElement).value)"><option v-if="eligible.length || activeFileChoice === 'planned'" value="planned">Planned writes</option><option v-for="a in records" :key="a.id" :value="a.id">Change {{ a.change_id }} · Revision {{ a.revision }}</option></select></label>
        <p v-if="!record && inbox.dirty" class="t2 sm pad">Save your edited values to update this preview.</p>
        <template v-if="filePreview">
          <div v-if="record && partialAcceptance(record)" class="pad"><InboxAcceptance :acceptance="record" :album-id="albumId" :phone="phone" /></div>
          <InboxDiff :key="activeFileChoice" :preview="filePreview" :title="filesTitle" :note="filesNote" :fields="record ? record.ops.length : inbox.shown.length" :phone="phone" :empty="record ? 'No file changes were recorded.' : 'The files already match the selected values.'" />
          <div v-if="inbox.reviewRequired && !record" class="pad"><button type="button" class="key sm" :disabled="inbox.dirty || inbox.busy" @click="inbox.reviewPreview(filePreview.digest)">I reviewed the updated changes</button></div>
        </template>
        <div v-else-if="record" class="pad"><InboxAcceptance :acceptance="record" :album-id="albumId" :phone="phone" /></div>
        <p v-else-if="inbox.previewing || inbox.detailRefreshing" class="t2 sm pad" role="status">Checking the selected fields against the files...</p>
        <p v-else-if="inbox.shown.length" class="t2 sm pad">The selected preview is unavailable.</p>
        <p v-else-if="eligible.length" class="t2 sm pad">Switch on fields to see what Accept would write.</p>
        <p v-else class="t2 sm pad">No completed writes to show. See Talkback for review outcomes.</p>
        <InboxDiff v-if="!albumId && !filePreview && !record" :preview="d.current.preview" title="As proposed" note="Recorded with the revision" :phone="phone" />
      </div>
      <div v-show="tab === 'talkback'" id="panel-talkback" role="tabpanel" aria-labelledby="tab-talkback">
        <div class="ib-sec"><h3><LibTip title="Talkback" :note="tip(inboxNotes.talkback)">Talkback</LibTip></h3></div>
        <ol class="ib-thread">
          <li v-for="{ event: e, acceptance } in thread" :key="e.id" class="ib-ev-row" :class="e.actor_kind"><span class="sm"><span class="bold">{{ eventLine(e, d.current.ops, d.ops) }}</span> <span class="t2">{{ ago(e.at, now) }}</span></span><p v-if="e.body" class="ib-body-text">{{ e.body }}</p><InboxAcceptance v-if="acceptance" :acceptance="acceptance" :album-id="albumId" :phone="phone" /></li>
          <li v-for="a in otherAcceptances" :key="`acceptance-${a.id}`" class="ib-ev-row user"><span class="sm"><strong>{{ a.author }} accepted {{ a.ops.map(name).join(', ') }}</strong> <span class="t2">{{ ago(a.created_at, now) }}</span></span><InboxAcceptance :acceptance="a" :album-id="albumId" :phone="phone" /></li>
        </ol>
        <form class="col g8 pad" aria-label="Reply" @submit.prevent="send">
          <div v-if="askBlocked" class="note ib-ask-blocked col g4 sm" role="alert"><span>No pending fields remain, so this can no longer ask for changes. Your draft is kept.</span><div class="line g12 wrap"><button type="button" class="link sm" :disabled="inbox.busy || !inbox.replyDraft.trim()" @click="sendAsComment">Send as comment</button><button type="button" class="link sm" @click="inbox.replyAsking = false">Keep editing as comment</button></div></div>
          <label class="lbl-f">Reply<textarea ref="replyEl" v-model="inbox.replyDraft" class="ib-text" rows="3" maxlength="4000" @keydown="replyKey"></textarea></label>
          <div class="line g12 wrap">
            <span v-if="!phone" class="grow"></span>
            <button v-if="hasPending" type="button" class="rocker" :class="{ flat: phone }" role="switch" :aria-checked="inbox.replyAsking" @click="inbox.replyAsking = !inbox.replyAsking"><span class="rk" aria-hidden="true">ON<span class="rk-case"><span class="rk-paddle"></span></span>OFF</span><span class="rk-t"><span class="rk-name"><LibTip title="Ask for changes" :note="tip(inboxNotes.ask)">Ask for changes</LibTip></span></span></button>
            <button type="submit" class="key sm ib-send" :class="{ 'ib-send-row': phone }" data-wide="Ask for changes" :disabled="inbox.busy || !inbox.replyDraft.trim() || askBlocked"><span>{{ inbox.replyAsking ? 'Ask for changes' : 'Send comment' }}</span></button>
          </div>
        </form>
      </div>
    </div>
    <InboxBar v-if="d && !phone" ref="bar" @files="openFiles" />
  </section>
</template>

<style scoped>
.rs .pad { padding: 12px 14px; } .rs .ib-body { scrollbar-width: thin; }
.rs .ib-head { display: flex; align-items: flex-start; gap: 14px; } .rs .ib-head > .col { min-width: 0; }
.rs .ib-title { font-size: 19px; font-weight: 700; line-height: 1.25; overflow-wrap: anywhere; }
.rs .ib-conf { flex: none; align-items: center; gap: 2px; padding: 8px 10px; } .rs .ib-conf .lcd-big { font-size: 24px; } .rs .ib-conf .lcd-l { font-size: 11px; }
.rs .ib-why { margin: 0 14px 12px; } .rs .ib-why-summary { margin-top: 12px; }
.rs .ib-why .t2, .rs .ib-reason, .rs .ib-body-text { white-space: pre-wrap; overflow-wrap: anywhere; }
.rs .clamp2 { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; } .rs .ib-self { align-self: flex-start; }
.rs .ib-tabs { position: sticky; top: 0; z-index: 3; align-items: center; background: var(--win); }
.rs .ib-body.ib-keep-pinned > [role="tabpanel"] { min-height: calc(100% - var(--ib-tabs-height, 0px)); }
.rs .ib-tabs .segk button { height: 36px; padding: 0 12px; font-size: 13px; }
.rs .ib-phone-tools { padding: 0 12px; border-bottom: 1px solid var(--line); } .rs .ib-phone-tools button { min-height: 44px; }
.rs .ib-tools { min-height: 28px; } .rs .ib-moved, .rs .ib-ev-row { border-bottom: 1px solid var(--line); }
.rs .ib-tapes, .rs .ib-thread, .rs .ib-ev-row { display: flex; flex-direction: column; } .rs .ib-tapes { align-items: flex-start; gap: 8px; }
.rs .ib-tapes .sug { max-width: 100%; flex-wrap: wrap; padding-inline: calc(2% + 10px); }
.rs .ib-tapes .sug-v, .rs .ib-tapes .sug-s, .rs .meta dd { min-width: 0; white-space: normal; overflow-wrap: anywhere; }
.rs .sug.tape { cursor: default; } .rs a.sug { text-decoration: none; }
.rs .ib-thread { margin: 0; padding: 0; list-style: none; } .rs .ib-ev-row { gap: 4px; padding: 10px 14px; overflow-wrap: anywhere; }
.rs .ib-ev-row.user { box-shadow: inset 3px 0 0 var(--sun); } .rs .ib-ev-row.system { color: var(--text-2); } .rs .ib-ask-blocked { padding: 8px 10px; border-color: var(--yellow); }
.rs .key.ib-send { display: inline-grid; place-items: center; } .rs .key.ib-send > span, .rs .key.ib-send::after { grid-area: 1 / 1; }
.rs .key.ib-send::after { content: attr(data-wide); visibility: hidden; } .rs .key.ib-send-row { flex: 1 1 100%; }
@media (max-width: 719px) {
  .rs .ib-body { scrollbar-width: none; } .rs .pad { padding: 10px 12px; } .rs .ib-why { margin: 0 12px 10px; } .rs .ib-why-summary { margin-top: 10px; }
  .rs .ib-head { gap: 10px; } .rs .ib-tabs { padding: 8px; } .rs .ib-tabs .segk button { gap: 4px; height: 44px; padding: 0 4px; } .rs .ib-why .link { min-height: 30px; }
}
@media (max-width: 400px) { .rs .ib-detail .tb { gap: 6px; } .rs .ib-detail .tb .stripes { display: none; } .rs .ib-detail .tb h2 { margin-right: auto; } }
@media (max-width: 380px) { .rs .ib-tabs .segk button { font-size: 11.5px; letter-spacing: .03em; } }
</style>
