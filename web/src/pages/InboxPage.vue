<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { onBeforeRouteLeave, onBeforeRouteUpdate, useRoute, useRouter } from 'vue-router'
import DetectError from '../components/DetectError.vue'
import Icon from '../components/Icon.vue'
import InboxBar from '../components/InboxBar.vue'
import InboxDetail from '../components/InboxDetail.vue'
import InboxList from '../components/InboxList.vue'
import LibSplit from '../components/LibSplit.vue'
import Modal from '../components/Modal.vue'
import { isTyping, keepNum, readNum, usePhone, useStacked, vVars } from '../lib/async'
import { blurActiveInput, useKeys } from '../lib/keys'
import { useAgents } from '../stores/agents'
import { useHelp } from '../stores/help'
import { filtersFromQuery, filtersToQuery, useInbox } from '../stores/inbox'

const route = useRoute(), router = useRouter(), phone = usePhone(), stacked = useStacked()
const list = ref<InstanceType<typeof InboxList>>(), proposal = ref<InstanceType<typeof InboxDetail>>()
const inbox = useInbox(), agents = useAgents(), help = useHelp()
const clamp = (v: number) => Math.min(640, Math.max(300, v)), listW = ref(clamp(readNum('inbox.list', 420)))
const moveList = (d: number) => { listW.value = clamp(listW.value + d); keepNum('inbox.list', listW.value) }
const widths = computed(() => ({ '--list-w': `${listW.value}px` }))
const id = computed(() => (route.params.id ? Number(route.params.id) : undefined))
const close = () => void router.push({ path: '/inbox', query: filtersToQuery(inbox.filters) })

const leaveAsk = ref(false), keepEditingBtn = ref<HTMLButtonElement>(), pendingFocusId = ref<number | null>(null)
let leaveResolve: ((allow: boolean) => void) | null = null, leaveReturnFocus: HTMLElement | null = null

const leaveMessage = computed(() => {
  const items = [inbox.hasValueDrafts && 'unsaved value edits', inbox.hasReplyDraft && 'an unsent Talkback reply', inbox.hasDeclineDraft && 'an unsent Decline reason'].filter(Boolean) as string[]
  if (!items.length) return 'Leaving this proposal discards your unsaved changes.'
  const joined = items.length === 1 ? items[0] : items.length === 2 ? `${items[0]} and ${items[1]}` : `${items.slice(0, -1).join(', ')}, and ${items.at(-1)}`
  return `You have ${joined}. Leaving this proposal discards ${items.length === 1 && !inbox.hasValueDrafts ? 'it' : 'them'}.`
})
function resolveLeave(allow: boolean) {
  const done = leaveResolve, restore = !allow ? leaveReturnFocus : null
  leaveResolve = null; leaveReturnFocus = null; leaveAsk.value = false; done?.(allow)
  if (restore?.isConnected) void nextTick(() => restore.focus())
}
function confirmDiscard(): Promise<boolean> {
  if (!inbox.hasUnsaved) return Promise.resolve(true)
  if (leaveResolve) resolveLeave(false)
  leaveReturnFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null
  leaveAsk.value = true; void nextTick(() => keepEditingBtn.value?.focus())
  return new Promise<boolean>((resolve) => { leaveResolve = resolve })
}
onBeforeRouteUpdate((to, from) => (!from.params.id || String(to.params.id ?? '') === String(from.params.id) ? true : confirmDiscard()))
onBeforeRouteLeave(() => (inbox.enabled === false || !id.value ? true : confirmDiscard()))
const onBeforeUnload = (e: BeforeUnloadEvent) => { if (inbox.hasUnsaved) { e.preventDefault(); e.returnValue = '' } }
watch(() => inbox.enabled, (on) => { if (on === false) void router.replace('/library') }, { immediate: true })
const retryDetect = async () => { await inbox.detect(); if (inbox.enabled) { void agents.loadConnections(); void inbox.loadList(); if (id.value) void inbox.open(id.value) } }
const tryRestoreFocus = () => { if (pendingFocusId.value !== null && !id.value && list.value?.focusRow(pendingFocusId.value)) pendingFocusId.value = null }

useKeys([
  { key: 'Escape', inInput: true, run: () => {
    if (inbox.declining && proposal.value?.cancelDecline()) return true
    if (blurActiveInput()) return true
    if (id.value) { close(); return true }
    return !!list.value?.clearRow()
  } },
  { key: 's', mod: true, inInput: true, run: () => { if (!id.value) return false; proposal.value?.saveValues(); return true } },
  { key: 'd', mod: true, shift: true, inInput: true, run: () => { if (!id.value) return false; proposal.value?.discardValues(); return true } },
  { key: 'Enter', mod: true, run: (e) => !isTyping(e) && !!id.value && !inbox.declining && !!proposal.value?.accept() },
  { key: 'ArrowUp', run: () => !inbox.declining && !!list.value?.step(-1) },
  { key: 'ArrowDown', run: () => !inbox.declining && !!list.value?.step(1) },
  { key: 'k', run: () => !inbox.declining && !!list.value?.step(-1) },
  { key: 'j', run: () => !inbox.declining && !!list.value?.step(1) },
  { key: 'Enter', run: () => !id.value && !!list.value?.openRow() },
  { key: '/', run: () => !inbox.declining && (list.value?.focusSearch(), true) },
  { key: 'a', run: () => !!id.value && !inbox.declining && !!proposal.value?.accept() },
  { key: 'd', run: () => !!id.value && !inbox.declining && !!proposal.value?.openDecline() },
  { key: 's', run: () => !!id.value && !inbox.declining && !!proposal.value?.toggleAllFields() },
  { key: 'e', run: () => !!id.value && !inbox.declining && !!proposal.value?.toggleFold() },
  { key: '1', run: () => !!id.value && !inbox.declining && (proposal.value?.chooseTab('fields'), true) },
  { key: '2', run: () => !!id.value && !inbox.declining && (proposal.value?.chooseTab('brief'), true) },
  { key: '3', run: () => !!id.value && !inbox.declining && (proposal.value?.chooseTab('files'), true) },
  { key: '4', run: () => !!id.value && !inbox.declining && (proposal.value?.chooseTab('talkback'), true) },
  { key: 'r', run: () => !!id.value && !inbox.declining && !!proposal.value?.focusReply() },
  { key: 'o', run: () => !!id.value && !inbox.declining && !!proposal.value?.openAlbum() },
  { key: 'm', run: () => !inbox.declining && (void router.push('/inbox/memory'), true) },
], { enabled: () => inbox.enabled === true })

onMounted(async () => { window.addEventListener('beforeunload', onBeforeUnload); if (inbox.enabled === null) await inbox.detect(); if (inbox.enabled) void agents.loadConnections() })
watch(() => route.query, (q) => { if (inbox.enabled !== false && (route.name === 'inbox' || route.name === 'proposal')) inbox.setFilters(filtersFromQuery(q)) }, { immediate: true })
watch(id, async (next, prev) => {
  help.note = null; if (inbox.enabled === false) return
  if (next) { pendingFocusId.value = null; void inbox.open(next); if (stacked.value) { await nextTick(); proposal.value?.focusHeading(!phone.value) } }
  else { inbox.close(); if (prev && stacked.value) { pendingFocusId.value = prev; await nextTick(); tryRestoreFocus() } }
}, { immediate: true })
watch(() => inbox.proposals, () => { if (pendingFocusId.value !== null) void nextTick(tryRestoreFocus) })
onBeforeUnmount(() => { window.removeEventListener('beforeunload', onBeforeUnload); if (leaveResolve) resolveLeave(false); help.note = null; inbox.close() })
</script>

<template>
  <DetectError v-if="inbox.enabled === null && inbox.detectError" title="Inbox" :error="inbox.detectError" :busy="inbox.detecting" back-to="/library" win-class="ib-detect-err" @retry="retryDetect" />
  <div v-else-if="phone" class="stack">
    <InboxDetail v-if="id" :key="id" ref="proposal" phone @close="close" />
    <div v-if="id && help.note" class="win slot tall" role="note"><div class="lib-note"><span class="tip-head"><span class="grow bold">{{ help.note.title }}</span><button type="button" class="wbtn" aria-label="Close the note" @click="help.note = null"><Icon name="close" /></button></span><p class="t2">{{ help.note.text }}</p></div></div>
    <InboxBar v-if="id" :key="id" phone @files="(aid, focus) => proposal?.openFiles(aid, focus)" />
    <InboxList v-else ref="list" />
  </div>
  <main v-else v-vars="widths" class="lib-main ib-page">
    <InboxList ref="list" class="ib-list" :class="{ wide: !id }" :selected="id" />
    <LibSplit v-if="id" label="proposal list" @move="moveList" />
    <InboxDetail v-if="id" :key="id" ref="proposal" class="ib-main" @close="close" />
  </main>
  <Modal v-if="leaveAsk" title="Discard unsaved changes?" role="alertdialog" led="warn" :closable="false" max-width="480px" describedby="ib-leave-d" @close="resolveLeave(false)">
    <div id="ib-leave-d" class="col g10 ask-body"><p>{{ leaveMessage }}</p></div>
    <div class="ask-keys"><button ref="keepEditingBtn" type="button" class="key" @click="resolveLeave(false)">Keep editing</button><button type="button" class="key sun" @click="resolveLeave(true)">Discard</button></div>
  </Modal>
</template>

<style scoped>
.rs .ib-list { flex: 0 0 var(--list-w); } .rs .ib-list.wide, .rs .ib-main { flex: 1 1 0; } .rs .tip-head { display: flex; align-items: center; gap: 8px; }
</style>
