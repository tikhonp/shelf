<script setup lang="ts">
import { onMounted, reactive, ref, watch } from 'vue'
import { RouterLink, useRouter } from 'vue-router'
import type { MemoryDoc, MemoryLayer } from '../api/agents'
import Icon from '../components/Icon.vue'
import ScrollMore from '../components/ScrollMore.vue'
import { toggleIn, useMinute, usePhone } from '../lib/async'
import { ago } from '../lib/format'
import { evidenceText } from '../lib/inbox'
import { blurActiveInput, useKeys } from '../lib/keys'
import { useInbox } from '../stores/inbox'
import { useMemory, type StatusFilter } from '../stores/memory'

const router = useRouter(), phone = usePhone(), inbox = useInbox(), memory = useMemory(), now = useMinute()
const layers: { id: MemoryLayer; label: string; about: string }[] = [
  { id: 'rule', label: 'Rules', about: 'Rules users set. An agent can only propose one; a user confirms it.' },
  { id: 'preference', label: 'Preferences', about: 'What agents learned from reviews and edits. They guide new proposals at once; correct or delete any of them.' },
  { id: 'context', label: 'Context', about: 'Notes, research and checkpoints agents keep between runs.' },
]
const statuses: { id: StatusFilter; label: string }[] = [{ id: 'all', label: 'All' }, { id: 'active', label: 'Active' }, { id: 'proposed', label: 'Proposed' }, { id: 'deleted', label: 'Deleted' }]
const statusWords = { active: 'Active', proposed: 'Proposed', deleted: 'Deleted' } as const
const statusClasses = { active: 'done', proposed: 'partial', deleted: 'canceled' } as const

interface DocDraft { title: string; scope: string; body: string; confidence: string }
const adding = ref(false), rule = ref({ key: '', title: '', scope: '', body: '' }), addError = ref('')
const resetting = ref(false), resetLayers = ref<MemoryLayer[]>([]), resetError = ref('')
const editing = reactive<Record<number, boolean>>({}), asking = reactive<Record<number, boolean>>({}), busy = reactive<Record<number, boolean>>({})
const drafts = reactive<Record<number, DocDraft>>({}), docErr = reactive<Record<number, string>>({})

watch(() => inbox.enabled, (on) => { if (on === false) void router.replace('/library') }, { immediate: true })
onMounted(async () => { if (inbox.enabled === null) await inbox.detect(); if (inbox.enabled) void memory.load() })

async function addRule() {
  addError.value = ''
  const r = await memory.create(rule.value)
  if (r.ok) { rule.value = { key: '', title: '', scope: '', body: '' }; adding.value = false } else addError.value = r.error ?? 'Not saved'
}
async function reset() {
  resetError.value = ''
  const r = await memory.reset(resetLayers.value)
  if (r.ok) { resetting.value = false; resetLayers.value = [] } else resetError.value = r.error ?? 'Not reset'
}
function startEdit(d: MemoryDoc) {
  drafts[d.id] = { title: d.title, scope: d.scope, body: d.body, confidence: d.confidence == null ? '' : String(d.confidence) }
  docErr[d.id] = ''; editing[d.id] = true; asking[d.id] = false
}
function cancelEdit(id: number) { editing[id] = false; delete drafts[id] }
async function runDoc(id: number, fn: () => ReturnType<typeof memory.confirm>, after?: () => void) {
  busy[id] = true; docErr[id] = ''
  const r = await fn(); busy[id] = false
  if (r.ok) after?.(); else docErr[id] = r.error ?? 'Not saved'
}
function saveDoc(d: MemoryDoc) {
  const dr = drafts[d.id]; if (!dr) return
  const payload = {
    title: dr.title, scope: dr.scope, body: dr.body,
    ...(d.layer === 'rule' ? {} : { confidence: dr.confidence === '' ? null : Math.max(0, Math.min(100, Number(dr.confidence))) }),
  }
  return runDoc(d.id, () => memory.correct(d, payload), () => cancelEdit(d.id))
}
const confirmDoc = (d: MemoryDoc) => runDoc(d.id, () => memory.confirm(d))
const removeDoc = (d: MemoryDoc) => runDoc(d.id, () => memory.remove(d), () => { asking[d.id] = false })

useKeys([
  { key: 'Escape', inInput: true, run: () => {
    if (blurActiveInput()) return true
    const askIds = Object.keys(asking).filter((k) => asking[Number(k)])
    if (askIds.length) { for (const k of askIds) asking[Number(k)] = false; return true }
    if (resetting.value) { resetting.value = false; return true }
    if (adding.value) { adding.value = false; return true }
    const editIds = Object.keys(editing).filter((k) => editing[Number(k)])
    if (editIds.length) { for (const k of editIds) cancelEdit(Number(k)); return true }
    void router.push('/inbox')
    return true
  } },
  { key: '1', run: () => { void memory.show('rule'); return true } },
  { key: '2', run: () => { void memory.show('preference'); return true } },
  { key: '3', run: () => { void memory.show('context'); return true } },
  { key: 'n', run: () => { if (memory.layer !== 'rule') void memory.show('rule'); adding.value = true; return true } },
], { enabled: () => inbox.enabled === true })
</script>

<template>
  <div :class="phone ? 'stack' : 'page'">
    <section class="win mem-win" aria-labelledby="mem-h">
      <div class="tb">
        <RouterLink class="wbtn" to="/inbox" aria-label="Back to the inbox" title="Inbox"><Icon name="back" /></RouterLink>
        <h1 id="mem-h">Memory</h1><span class="stripes"></span>
        <a class="wbtn txt" href="/api/inbox/memory/export" download>Export</a>
        <button type="button" class="wbtn txt" @click="resetting = !resetting">{{ phone ? 'Reset' : 'Reset memory' }}</button>
      </div>
      <div class="vscroll">
        <div class="col g10 pad bar">
          <div class="segk block" role="radiogroup" aria-label="Layer"><button v-for="l in layers" :key="l.id" type="button" role="radio" :aria-checked="memory.layer === l.id" @click="memory.show(l.id)">{{ l.label }}</button></div>
          <p class="t2 sm">{{ layers.find((l) => l.id === memory.layer)?.about }} Memory changes no tags or files, and no rule lets an agent skip review.</p>
          <div class="segk" :class="{ block: phone }" role="radiogroup" aria-label="Status"><button v-for="s in statuses" :key="s.id" type="button" role="radio" :aria-checked="memory.status === s.id" @click="memory.show(memory.layer, s.id)">{{ s.label }}</button></div>
          <div v-if="memory.layer === 'rule' && !adding" class="line g8 wrap"><button type="button" class="key sm" @click="adding = true"><Icon name="plus" size="s" />New rule</button></div>
        </div>
        <form v-if="adding" class="col g8 pad bar" aria-label="New rule" @submit.prevent="addRule">
          <label class="lbl-f">Key<input v-model="rule.key" class="lib-in mono" maxlength="120" placeholder="dates.original" required /></label>
          <label class="lbl-f">Title<input v-model="rule.title" class="lib-in" maxlength="200" required /></label>
          <label class="lbl-f">Scope<input v-model="rule.scope" class="lib-in" maxlength="500" placeholder="All albums" /></label>
          <label class="lbl-f">Rule<textarea v-model="rule.body" class="ib-text" rows="5" required></textarea></label>
          <p v-if="addError" class="bad-text sm" role="alert">{{ addError }}</p>
          <div class="line g8"><button type="submit" class="key sm sun">Add rule</button><button type="button" class="key sm" @click="adding = false">Cancel</button></div>
        </form>
        <div v-if="resetting" class="note ask" role="alertdialog" aria-label="Reset memory">
          <div class="col g8 grow">
            <span class="bold">Reset which layers?</span>
            <span class="sub">Rules and context are removed. Preferences become deleted entries, so old feedback can't bring them back. Download an export first to keep a copy.</span>
            <div class="line g12 wrap"><label v-for="l in layers" :key="l.id" class="ib-check"><input type="checkbox" :checked="resetLayers.includes(l.id)" @change="resetLayers = toggleIn(resetLayers, l.id)" />{{ l.label }}</label></div>
            <p v-if="resetError" class="bad-text sm" role="alert">{{ resetError }}</p>
          </div>
          <button type="button" class="key sm" @click="resetting = false">Cancel</button>
          <button type="button" class="key sm sun" :disabled="!resetLayers.length" @click="reset">Reset</button>
        </div>
        <p v-if="memory.error" class="bad-text pad" role="alert">{{ memory.error }}</p>
        <div v-if="!memory.loading && !memory.docs.length && !memory.error" class="empty"><h2>Nothing here</h2></div>
        <article v-for="d in memory.docs" :key="d.id" class="mem" :class="d.status" :aria-labelledby="`mem-${d.id}`">
          <div class="line g8 wrap"><h3 :id="`mem-${d.id}`" class="grow">{{ d.title }}</h3><span class="pill" :class="statusClasses[d.status]">{{ statusWords[d.status] }}</span></div>
          <p class="t2 sm"><span class="mono">{{ d.key }}</span> · version {{ d.version }} · {{ d.author_kind === 'agent' ? 'Agent' : 'User' }} {{ d.author }} · {{ ago(d.updated_at, now) }}</p>
          <p v-if="d.corrected_event" class="t2 sm">A user corrected or deleted this (event {{ d.corrected_event }}). An agent needs newer evidence to change it.</p>
          <template v-if="!editing[d.id]">
            <p v-if="d.scope" class="sm"><span class="bold">Scope:</span> {{ d.scope }}</p>
            <p class="body">{{ d.body }}</p>
            <p v-if="d.confidence != null" class="t2 sm">Confidence {{ d.confidence }}%</p>
            <div v-if="d.evidence.length" class="col g4"><span class="lbl-f">Why it exists</span><ul class="ev"><li v-for="(e, i) in d.evidence" :key="i" class="sm"><RouterLink v-if="e.proposal != null" :to="`/inbox/${e.proposal}`">{{ evidenceText(e) }}</RouterLink><span v-else>{{ evidenceText(e) }}</span></li></ul></div>
          </template>
          <form v-else-if="drafts[d.id]" class="col g8" @submit.prevent="saveDoc(d)">
            <label class="lbl-f">Title<input v-model="drafts[d.id]!.title" class="lib-in" maxlength="200" required /></label>
            <label class="lbl-f">Scope<input v-model="drafts[d.id]!.scope" class="lib-in" maxlength="500" /></label>
            <label class="lbl-f">Text<textarea v-model="drafts[d.id]!.body" class="ib-text" rows="6" required></textarea></label>
            <label v-if="d.layer !== 'rule'" class="lbl-f">Confidence, 0 to 100<input v-model="drafts[d.id]!.confidence" class="lib-in num" type="number" min="0" max="100" /></label>
            <div class="line g8 wrap"><button type="submit" class="key sm sun" :disabled="!!busy[d.id]">Save correction</button><button type="button" class="key sm" :disabled="!!busy[d.id]" @click="cancelEdit(d.id)">Cancel</button></div>
          </form>
          <p v-if="docErr[d.id]" class="bad-text sm" role="alert">{{ docErr[d.id] }}</p>
          <div v-if="asking[d.id]" class="note mem-ask" role="alertdialog" :aria-label="`Delete ${d.title}`">
            <span class="grow sm">{{ d.layer === 'preference' ? 'Delete. A later run needs new evidence to bring it back.' : 'Delete it for good.' }}</span>
            <button type="button" class="key sm" @click="asking[d.id] = false">Cancel</button>
            <button type="button" class="key sm sun" :disabled="!!busy[d.id]" @click="removeDoc(d)">Delete</button>
          </div>
          <div v-else-if="d.status !== 'deleted' && !editing[d.id]" class="line g8 wrap">
            <button v-if="d.status === 'proposed'" type="button" class="key sm sun" :disabled="!!busy[d.id]" @click="confirmDoc(d)">Confirm rule</button>
            <button type="button" class="key sm" :disabled="!!busy[d.id]" @click="startEdit(d)">Correct</button>
            <button type="button" class="key sm" :disabled="!!busy[d.id]" @click="asking[d.id] = true">Delete</button>
          </div>
        </article>
        <div v-if="memory.next !== null" class="pad"><ScrollMore :load="memory.more" :count="memory.docs.length" :busy="memory.loading" /></div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.rs .bar { border-bottom: 1px solid var(--ink); }
.rs .ask { margin: 12px 14px; align-items: flex-end; flex-wrap: wrap; }
.rs .page > .mem-win { flex: 1; max-width: 1000px; margin: 0 auto; }
.rs .mem { display: flex; flex-direction: column; gap: 8px; padding: 14px; border-bottom: 1px solid var(--line); }
.rs .mem.deleted { opacity: .8; } .rs .mem h3 { font-size: 16px; font-weight: 600; }
.rs .body { white-space: pre-wrap; overflow-wrap: anywhere; }
.rs .ev { display: flex; flex-direction: column; gap: 2px; margin: 0; padding-left: 18px; }
.rs .mem-ask { align-items: center; flex-wrap: wrap; }
@media (max-width: 719px) { .rs .segk.block button { min-width: 0; padding: 0 6px; letter-spacing: .03em; } }
@media (max-width: 380px) { .rs .tb { gap: 6px; } .rs .tb .stripes { display: none; } .rs .tb #mem-h { margin-right: auto; } }
</style>
