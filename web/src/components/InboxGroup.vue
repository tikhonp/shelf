<script setup lang="ts">
import { computed, effectScope, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch, type EffectScope } from 'vue'
import type { Op, TagOp } from '../api/agents'
import { count } from '../lib/format'
import { coverSrc, decidedLine, decisionClass, decisionWord, fieldGroup, isLong, opLabel, opName, trackLabel, wasLine } from '../lib/inbox'
import { fieldNote, inboxNotes } from '../lib/notes'
import { held, retryable, selectable, useInbox } from '../stores/inbox'
import Cover from './Cover.vue'
import Icon from './Icon.vue'
import InboxCoverDialog from './InboxCoverDialog.vue'
import InboxValues from './InboxValues.vue'
import LibTip from './LibTip.vue'

const props = defineProps<{ id: string; label: string; ops: Op[]; phone?: boolean; folded: boolean }>()
const emit = defineEmits<{ fold: []; reveal: [id: string] }>()
const inbox = useInbox(), d = computed(() => inbox.detail!), bank = ref<HTMLElement>()

const eligible = computed(() => props.ops.filter((o) => d.value && selectable(d.value, o.id)).map((o) => o.id))
const on = computed(() => eligible.value.filter((id) => inbox.selected.includes(id)).length)
const decisions = computed(() => d.value?.ops.filter((x) => props.ops.some((o) => o.id === x.id)) ?? [])
const summary = computed(() => [
  eligible.value.length ? `${on.value} of ${eligible.value.length} on` : '',
  decisions.value.some((o) => retryable(d.value, o)) ? 'Retry available' : '',
  ...(['accepted', 'declined'] as const).map((s) => { const n = decisions.value.filter((o) => o.decision === s && !retryable(d.value, o)).length; return n ? `${n} ${s}` : '' }),
].filter(Boolean).join(' · '))

const pairs = computed(() => props.ops.flatMap((op) => (op.requires ?? []).filter((id) => props.ops.some((o) => o.id === id)).map((id) => ({ from: id, to: op.id, label: `${opName(props.ops, id)} and ${opName(props.ops, op.id)} go together` }))))
const cableNote = computed(() => [...pairs.value.map((p) => `${p.label}.`), inboxNotes.cable].join(' '))
const cableIds = computed(() => [...new Set(pairs.value.flatMap((p) => [p.from, p.to]))])
const ys = ref<Record<string, number>>({}), height = ref(0)
const cw = computed(() => (props.phone ? 38 : 46)), jack = computed(() => (props.phone ? 26 : 32)), ring = computed(() => (props.phone ? 8 : 9)), plug = computed(() => (props.phone ? 11 : 12))

let observer: ResizeObserver | null = null
function measure() {
  const el = bank.value; if (!el || !pairs.value.length || props.folded) return
  const top = el.getBoundingClientRect().top, next: Record<string, number> = {}
  for (const id of cableIds.value) {
    const row = el.querySelector<HTMLElement>(`[data-op="${id}"]`), sw = row?.querySelector<HTMLElement>('.ib-op-sw') ?? row
    if (sw) { const r = sw.getBoundingClientRect(); next[id] = Math.round(r.top - top + r.height / 2) }
  }
  ys.value = next; height.value = el.scrollHeight; el.querySelectorAll('.ib-op').forEach((n) => observer?.observe(n))
}
onMounted(() => { if (typeof ResizeObserver !== 'undefined') observer = new ResizeObserver(measure); if (bank.value) observer?.observe(bank.value); void nextTick(measure) })
onBeforeUnmount(() => observer?.disconnect())
watch(() => [pairs.value, props.folded], () => { if (bank.value) observer?.observe(bank.value); void nextTick(measure) })

const cables = computed(() => pairs.value.flatMap((p, i) => {
  const y1 = ys.value[p.from], y2 = ys.value[p.to]; if (y1 === undefined || y2 === undefined) return []
  const x = jack.value - 2, bow = (props.phone ? 0 : 2) + (i % 3) * 4, k = Math.min(20, Math.abs(y2 - y1) / 3), dir = y2 >= y1 ? 1 : -1
  return [{ key: `${p.from}-${p.to}`, d: `M${x} ${y1} C ${bow} ${y1 + k * dir}, ${bow} ${y2 - k * dir}, ${x} ${y2}`, hi: `M${x - 2} ${y1 + 2 * dir} C ${bow + 2} ${y1 + (k + 1) * dir}, ${bow + 2} ${y2 - (k + 2) * dir}, ${x - 2} ${y2 - 3 * dir}` }]
}))
const jacks = computed(() => cableIds.value.filter((id) => ys.value[id] !== undefined).map((id) => ({ id, y: ys.value[id]! })))

const open = reactive<Record<string, boolean>>({}), split = reactive<Record<string, boolean>>({}), showMore = reactive<Record<string, boolean>>({})
const regrouped = reactive<Record<string, Map<number, string[]>>>({})
watch(() => d.value?.head, () => { for (const k of Object.keys(regrouped)) delete regrouped[k] })
watch(() => inbox.drafts, (dr) => { for (const k of Object.keys(regrouped)) if (!dr[k]) delete regrouped[k] })

const artPreview = ref<{ url: string; label: string } | null>(null), artTrigger = ref<HTMLElement | null>(null)
const openArt = (url: string, lbl: string, e: Event) => { artTrigger.value = (e.currentTarget as HTMLElement) ?? null; artPreview.value = { url, label: lbl } }
const closeArt = () => { artPreview.value = null; void nextTick(() => artTrigger.value?.focus()) }
const shown = (vs: string[]) => (vs.length ? vs.join(' / ') : 'Removed')
const blockLabel = (ids: number[]) => (ids.length === 1 ? trackLabel(d.value, ids[0]!) : count(ids.length, 'track'))
const was = (opId: string, ids: number[]) => wasLine(ids.map((id) => d.value.live?.before?.[opId]?.[String(id)]))

function groupMatching(op: TagOp) {
  regrouped[op.id] = new Map(inbox.tracksOf(op).map((t) => [t.track_id, inbox.values(op, t.track_id)]))
  split[op.id] = false
}
function leaveOut(opId: string, trackId: number, idx: number) {
  inbox.dropTrack(opId, trackId)
  void nextTick(() => {
    const val = bank.value?.querySelector<HTMLElement>(`[data-op="${opId}"] .ib-op-val`)
    const groups = val?.querySelectorAll<HTMLElement>('.ib-val-group')
    const target = groups?.length ? groups[Math.min(idx, groups.length - 1)] : undefined
    ;(target?.querySelector<HTMLElement>('input, textarea, .lf-add, button') ?? val?.querySelector<HTMLElement>('input, textarea, button'))?.focus()
  })
}

const opsById = computed(() => new Map(props.ops.map((o) => [o.id, o])))
function makeRow(id: string) {
  const opRef = computed(() => opsById.value.get(id)!), draftRef = computed(() => inbox.drafts[id]), conflictRef = computed(() => inbox.conflictByOp.get(id)), pickedRef = computed(() => inbox.selected.includes(id))
  return computed(() => {
    const op = opRef.value, detail = d.value, dr = draftRef.value, conflict = conflictRef.value
    const dec = detail.ops.find((o) => o.id === op.id), pending = dec?.decision === 'pending' && detail.state !== 'withdrawn', retry = !!dec && retryable(detail, dec)
    const acc = dec?.acceptance != null ? detail.acceptances.find((a) => a.id === dec.acceptance) : undefined, partialRetry = retry && acc?.outcome.state === 'partial'
    const canPick = selectable(detail, op.id), picked = pickedRef.value, stale = pending && !!detail.live?.op_stale?.[op.id], edited = !!dr && !conflict
    const label = opLabel(op), note = !props.phone && op.type === 'tag' && op.field ? fieldNote(op.field) : ''
    const linked = detail.current.ops.filter((o) => op.requires?.includes(o.id) || o.requires?.includes(op.id)), crossLinks = linked.filter((o) => fieldGroup(o) !== fieldGroup(op) && !held(detail, o.id))
    const tag = op.type === 'tag' ? op : null, droppedSet = !conflict && dr?.dropped.length ? new Set(dr.dropped) : null
    const tracks = tag ? (droppedSet ? tag.tracks.filter((t) => !droppedSet.has(t.track_id)) : tag.tracks) : []
    const isSplit = !!split[op.id], regroup = regrouped[op.id], draftTracks = conflict ? undefined : dr?.tracks
    const lists: { ids: number[]; values: string[] }[] = []
    if (tag) {
      const byKey = new Map<string, { ids: number[]; values: string[] }>()
      for (const t of tracks) {
        const vals = draftTracks?.[t.track_id] ?? t.values, k = isSplit ? String(t.track_id) : JSON.stringify([regroup?.get(t.track_id) ?? t.values, vals])
        const entry = byKey.get(k); if (entry) entry.ids.push(t.track_id); else byKey.set(k, { ids: [t.track_id], values: vals })
      }
      lists.push(...byKey.values())
    }
    const spread = isSplit || lists.length > 1, visibleLists = showMore[op.id] ? lists : lists.slice(0, 5), dropped = (tag?.tracks.length ?? 0) - tracks.length
    const scope = op.type === 'cover' ? (op.action === 'remove' ? 'Folder and embedded covers' : inbox.everyTrack(op) ? 'Folder and every track' : 'Folder and tracks with a cover')
      : tracks.length === 1 ? trackLabel(detail, tracks[0]!.track_id) : `${tracks.length >= detail.current.base.length ? 'All ' : ''}${count(tracks.length, 'track')}`
    const proposed = op.type === 'cover' ? (op.action === 'remove' ? 'Remove artwork' : 'New cover')
      : !isSplit && lists.length > 1 ? `${shown(lists[0]?.values ?? [])}, and ${count(lists.length - 1, 'other list')}` : isSplit ? count(tracks.length, 'track') : shown(lists[0]?.values ?? [])
    const wasAll = was(op.id, tracks.map((t) => t.track_id))
    const phoneState = !tag ? scope : (() => { const v = spread ? count(lists.length, isSplit ? 'track' : 'list') : proposed; return wasAll ? `${v}, ${wasAll.replace(/^Was /, 'was ')}` : v })()
    return { op, dec, pending, retry, partialRetry, canPick, picked, stale, conflict, edited, label, note, linked, crossLinks, tag, tracks, isSplit, lists, spread, visibleLists, dropped, scope, proposed, wasAll, phoneState }
  })
}
const rowScopes = new Map<string, { scope: EffectScope; view: ReturnType<typeof makeRow> }>()
const rowView = (id: string) => { let e = rowScopes.get(id); if (!e) { const scope = effectScope(); e = { scope, view: scope.run(() => makeRow(id))! }; rowScopes.set(id, e) }; return e.view }
watch(() => props.ops, (ops) => { const keep = new Set(ops.map((o) => o.id)); for (const [id, e] of rowScopes) if (!keep.has(id)) { e.scope.stop(); rowScopes.delete(id) } })
onBeforeUnmount(() => { for (const e of rowScopes.values()) e.scope.stop(); rowScopes.clear() })
const rows = computed(() => props.ops.map((op) => rowView(op.id).value))
</script>

<template>
  <section class="ib-group" :aria-labelledby="`ib-group-${id}`">
    <div class="lib-h ib-group-head">
      <button :id="`ib-group-${id}`" type="button" class="ib-fold" :aria-expanded="!folded" :aria-controls="`ib-bank-${id}`" @click="emit('fold')"><Icon name="chevron" :class="{ folded }" /><span>{{ label }} <span v-if="summary" class="low">{{ summary }}</span></span></button>
      <button v-if="eligible.length" type="button" class="rocker flat" role="switch" :aria-label="`All on in ${label}`" :aria-checked="on === eligible.length" @click="inbox.switchFields(eligible, on !== eligible.length, label)">
        <span class="rk" aria-hidden="true"><span class="rk-case"><span class="rk-paddle"></span></span></span><span class="rk-name">{{ on === eligible.length ? 'All on' : on ? 'Some on' : 'All off' }}</span>
      </button>
    </div>
    <div v-show="!folded" :id="`ib-bank-${id}`" ref="bank" class="ib-bank" :class="{ cabled: pairs.length, narrow: phone }">
      <LibTip v-if="pairs.length && !folded" title="Linked fields" :note="phone ? '' : cableNote">
        <svg class="ib-cable" :width="cw" :height="height" :viewBox="`0 0 ${cw} ${height}`" role="img" :aria-label="pairs.map((p) => p.label).join('. ')">
          <path v-for="c in cables" :key="`s-${c.key}`" class="ib-cable-sh" :d="c.d" fill="none" :stroke-width="phone ? 7 : 8" stroke-linecap="round" transform="translate(2 3)" />
          <path v-for="c in cables" :key="`c-${c.key}`" class="ib-cable-c" :d="c.d" fill="none" :stroke-width="phone ? 5 : 6" stroke-linecap="round" />
          <path v-for="c in cables" :key="`h-${c.key}`" :d="c.hi" fill="none" stroke="rgba(255,255,255,.28)" stroke-width="1.5" stroke-linecap="round" />
          <g v-for="j in jacks" :key="j.id"><circle :cx="jack" :cy="j.y" :r="ring" class="ib-cable-ring" stroke-width="1.5" /><rect class="ib-cable-c" :x="jack - plug / 2 - 1" :y="j.y - plug / 2" :width="plug" :height="plug" rx="2.5" /></g>
        </svg>
      </LibTip>
      <div v-for="r in rows" :key="r.op.id" class="ib-op" :class="{ edited: r.edited, off: r.canPick && !r.picked, phone, closed: !open[r.op.id] }" :data-op="r.op.id">
        <div class="ib-op-row">
          <div class="ib-op-sw">
            <button v-if="r.canPick" type="button" class="rocker flat ib-paddle" role="switch" :aria-checked="r.picked" :aria-label="r.label" @click="inbox.toggle(r.op.id)"><span class="rk" aria-hidden="true"><span class="rk-case"><span class="rk-paddle"></span></span></span></button>
            <button type="button" class="ib-label rk-t" :aria-expanded="!!open[r.op.id]" @click="open[r.op.id] = !open[r.op.id]">
              <Icon name="chevron" :class="{ folded: !open[r.op.id] }" />
              <span class="col g4 grow">
                <span class="rk-name"><LibTip :title="r.label" :note="r.note">{{ r.label }}</LibTip></span>
                <span class="rk-state sm ell" :title="phone && !open[r.op.id] ? r.phoneState : r.scope">{{ phone && !open[r.op.id] ? r.phoneState : r.scope }}</span>
                <span v-if="phone && r.dec && !r.pending" class="sm" :class="r.retry && !r.partialRetry ? 'bad-text' : 't2'">{{ r.retry ? 'Retry available' : decisionWord(r.dec.decision) }}</span>
                <span v-else-if="phone && r.stale" class="sm t2">Changed since proposed</span>
              </span>
            </button>
            <span v-if="r.linked.length" class="sr">Goes with {{ r.linked.map(opLabel).join(', ') }}. They switch on and off together.</span>
          </div>
          <div v-if="!phone" class="ib-op-summary col g4"><span class="ell" :title="r.proposed">{{ r.proposed }}</span><span v-if="r.wasAll" class="lf-was ell" :title="r.wasAll">{{ r.wasAll }}</span></div>
          <div class="ib-op-side">
            <span v-if="r.edited" class="led stg" role="img" aria-label="Edited, not saved"></span>
            <span v-if="!phone && r.stale" class="pill partial">Changed since proposed</span>
            <span v-if="!phone && r.dec && !r.pending" class="pill" :class="r.retry ? (r.partialRetry ? 'partial' : 'failed') : decisionClass(r.dec.decision)">{{ r.retry ? 'Retry available' : decisionWord(r.dec.decision) }}</span>
          </div>
        </div>
        <div v-if="open[r.op.id]" class="ib-op-val col g8">
          <p v-if="r.conflict" class="bad-text sm" role="alert">Your draft for {{ r.conflict.originalLabel }} no longer matches this field ({{ r.conflict.reason }}).<template v-if="r.conflict.text"> Draft: <span class="mono">{{ r.conflict.text }}</span>.</template> <button type="button" class="link sm" @click="inbox.discard(r.conflict.opId)">Discard {{ r.conflict.originalLabel }} draft</button></p>
          <p v-if="r.linked.length" class="t2 sm">Goes with <template v-for="(other, i) in r.linked" :key="other.id">{{ i ? ', ' : '' }}<button v-if="r.crossLinks.includes(other)" type="button" class="link sm" @click="emit('reveal', other.id)">{{ opLabel(other) }}</button><template v-else>{{ opLabel(other) }}</template></template>.</p>
          <p v-if="r.tag?.anchor" class="t2 sm">MusicBrainz release <span class="mono">{{ r.tag.anchor }}</span></p>
          <template v-if="r.tag">
            <div v-if="r.pending && (r.tracks.length > 1 || r.isSplit)" class="line g8 wrap">
              <button v-if="!r.isSplit" type="button" class="key sm flat" @click="split[r.op.id] = true"><LibTip title="Per track" :note="phone ? '' : inboxNotes.perTrack">Per track</LibTip></button>
              <button v-else type="button" class="key sm flat" @click="groupMatching(r.tag)">Group matching values</button>
            </div>
            <div v-for="(list, i) in r.visibleLists" :key="list.ids[0]" class="col g4 ib-val-group" :class="{ 'ib-track': r.spread }">
              <div v-if="r.spread" class="line g8 ib-track-head">
                <span class="lbl-f grow ib-wrap" :title="list.ids.map((id) => trackLabel(d, id)).join(', ')">{{ blockLabel(list.ids) }}</span>
                <button v-if="r.pending && list.ids.length === 1 && r.tracks.length > 1" type="button" class="link sm" @click="leaveOut(r.op.id, list.ids[0]!, i)">Leave out</button>
              </div>
              <InboxValues v-if="r.pending && !r.conflict" :values="list.values" :label="r.spread ? `${r.label}, ${blockLabel(list.ids)}` : r.label" :long="isLong(r.op)" :genre="r.tag.field === 'genre' || r.tag.tag_key?.toUpperCase() === 'GENRE'" @update="(v) => inbox.setValues(r.op.id, list.ids, v)" />
              <p v-else class="ib-value">{{ shown(list.values) }}</p>
              <span v-if="was(r.op.id, list.ids)" class="lf-was ib-wrap" :title="was(r.op.id, list.ids)">{{ was(r.op.id, list.ids) }}</span>
            </div>
            <button v-if="r.lists.length > r.visibleLists.length" type="button" class="link sm" @click="showMore[r.op.id] = true">Show {{ count(r.lists.length - r.visibleLists.length, r.isSplit ? 'more track' : 'more list') }}</button>
          </template>
          <template v-else-if="r.op.type === 'cover' && r.op.action === 'replace'">
            <button v-if="r.op.image" type="button" class="ib-cover-btn" :aria-label="`Inspect ${r.label}, after`" @click="openArt(coverSrc(r.op.image), `${r.label}, after`, $event)"><Cover :url="coverSrc(r.op.image)" :size="72" /></button>
            <button v-if="r.pending && !r.conflict" type="button" class="rocker flat" role="switch" :aria-checked="inbox.everyTrack(r.op)" @click="inbox.setEveryTrack(r.op.id, !inbox.everyTrack(r.op))"><span class="rk" aria-hidden="true"><span class="rk-case"><span class="rk-paddle"></span></span></span><span class="rk-name">Embed in every track</span></button>
          </template>
          <p v-if="r.dec && decidedLine(r.dec)" class="t2 sm">{{ decidedLine(r.dec) }}. <template v-if="r.retry">{{ r.partialRetry ? 'The write only updated some files. You can retry this field for the remaining files.' : 'The write failed before any files were written. You can retry this field.' }}</template></p>
          <p v-if="r.dropped && r.pending" class="t2 sm">{{ count(r.dropped, 'track') }} left out.</p>
          <button v-if="r.edited && r.pending" type="button" class="link sm" @click="inbox.discard(r.op.id)">Undo my edits to {{ r.label }}</button>
        </div>
      </div>
    </div>
    <InboxCoverDialog v-if="artPreview" :url="artPreview.url" :label="artPreview.label" @close="closeArt" />
  </section>
</template>

<style scoped>
.rs .ib-group-head { top: var(--ib-tabs-height, 59px); gap: 4px 12px; padding-right: 10px; }
.rs .ib-fold { display: flex; align-items: center; gap: 6px; min-width: 0; min-height: 36px; padding: 0; border: 0; background: none; color: inherit; font: inherit; letter-spacing: inherit; text-align: left; text-transform: inherit; cursor: pointer; }
.rs .ib-fold .low { margin-left: 4px; } .rs .ib-fold svg { flex: none; width: 16px; }
.rs .ib-fold .folded, .rs .ib-label .folded { transform: rotate(-90deg); }
.rs .ib-group-head .rocker { flex: none; min-height: 36px; padding: 0; } .rs .ib-group-head .rk-name { min-width: 52px; font-size: 12px; }
.rs .ib-bank { position: relative; } .rs .ib-bank.cabled { padding-left: 36px; } .rs .ib-bank.cabled.narrow { padding-left: 26px; }
.ib-cable { position: absolute; left: 0; top: 0; pointer-events: none; overflow: visible; }
.ib-cable-sh { stroke: var(--ink); opacity: .5; } .ib-cable-ring { fill: var(--ink); stroke: var(--line); }
path.ib-cable-c { stroke: var(--red); pointer-events: visibleStroke; cursor: help; }
rect.ib-cable-c { fill: var(--red); stroke: var(--ink); pointer-events: auto; cursor: help; }
.rs .ib-op { container-type: inline-size; padding: 0 14px; border-bottom: 1px solid var(--line); scroll-margin-top: calc(var(--ib-tabs-height, 59px) + 48px); }
.rs .ib-op.edited { box-shadow: inset 3px 0 0 var(--sun); } .rs .ib-op.off .ib-op-summary { color: var(--text-2); }
.rs .ib-op-row { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1.4fr) auto; gap: 8px 12px; align-items: center; min-height: 63px; }
.rs .ib-op-sw { display: flex; align-items: center; gap: 8px; min-width: 0; } .rs .ib-paddle { flex: none; min-height: 44px; padding: 0; }
.rs .ib-label { display: flex; flex: 1 1 auto; flex-direction: row; align-items: center; gap: 6px; min-width: 0; min-height: 44px; padding: 0; border: 0; background: none; color: var(--text); text-align: left; cursor: pointer; }
.rs .ib-label > span, .rs .ib-op-summary { min-width: 0; } .rs .ib-label svg { flex: none; width: 15px; }
.rs .ib-label .rk-name { white-space: normal; overflow-wrap: anywhere; } .rs .ib-label .rk-state { max-width: 100%; }
.rs .ib-op-side { display: flex; flex-wrap: wrap; justify-content: flex-end; align-items: center; gap: 6px; } .rs .ib-op-side:empty { display: none; }
@container (max-width: 560px) { .rs .ib-op-side { max-width: 115px; } .rs .ib-op-side .pill { white-space: normal; text-align: center; } }
.rs .ib-op-val { align-items: flex-start; padding-bottom: 12px; min-width: 0; overflow-wrap: anywhere; } .rs .ib-op-val > div { width: 100%; min-width: 0; }
.rs .ib-track { padding-left: 10px; border-left: 2px solid var(--line); } .rs .ib-track-head { align-items: flex-start; } .rs .ib-track-head button { flex: none; }
.rs .ib-wrap, .rs .ib-value { white-space: pre-wrap; } .rs .ib-wrap { overflow-wrap: anywhere; }
.rs .ib-cover-btn { display: inline-flex; padding: 0; border: 0; border-radius: 3px; background: none; cursor: zoom-in; } .rs .ib-cover-btn:hover .cv { filter: brightness(1.08); }
.rs .ib-op.phone { padding: 0 10px; } .rs .ib-op.phone .ib-op-row { grid-template-columns: minmax(0, 1fr) auto; min-height: 71px; } .rs .ib-op.phone .rk-state { white-space: nowrap; }
@media (max-width: 719px) { .rs .ib-fold, .rs .ib-group-head .rocker { min-height: 44px; } .rs .ib-fold .low { display: block; margin-left: 0; } .rs .ib-group-head { padding-left: 8px; } }
</style>
