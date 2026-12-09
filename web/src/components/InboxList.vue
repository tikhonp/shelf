<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import type { Op, ProposalSummary } from '../api/agents'
import { useMinute, usePhone } from '../lib/async'
import { albumCoverUrl } from '../lib/covers'
import { finishedAt } from '../lib/format'
import { opLabel, stateClass, stateWord, summaryText } from '../lib/inbox'
import { blurInside, stepList } from '../lib/keys'
import { inboxNotes } from '../lib/notes'
import { useAgents } from '../stores/agents'
import { filtersToQuery, useInbox, type Filters, type StateFilter } from '../stores/inbox'
import Cover from './Cover.vue'
import Icon from './Icon.vue'
import LibTip from './LibTip.vue'
import PickMenu from './PickMenu.vue'
import Rotary from './Rotary.vue'
import ScrollMore from './ScrollMore.vue'
import SearchField from './SearchField.vue'

const props = defineProps<{ selected?: number }>()
const inbox = useInbox(), agents = useAgents(), route = useRoute(), router = useRouter(), now = useMinute(), phone = usePhone()
const root = ref<HTMLElement>(), searchEl = ref<InstanceType<typeof SearchField>>(), row = ref(-1), lastOpen = ref(0)
const searchText = ref(inbox.filters.q ?? '')
let searchTimer: ReturnType<typeof setTimeout> | undefined
const states: { id: StateFilter; label: string }[] = [{ id: 'pending', label: 'Pending' }, { id: 'reviewed', label: 'Reviewed' }, { id: 'withdrawn', label: 'Withdrawn' }, { id: 'all', label: 'All' }]
const kinds: { id: Filters['kind']; label: string }[] = [{ id: '', label: 'Tags and covers' }, { id: 'tag', label: 'Tags' }, { id: 'cover', label: 'Covers' }]
const agentOptions = computed(() => [{ id: 0, label: 'Every agent' }, ...agents.connections.map((c) => ({ id: c.id, label: c.revoked_at ? `${c.name} (revoked)` : c.name }))])
const set = (over: Partial<Filters>, replace = false) => void router[replace ? 'replace' : 'push']({ path: route.path, query: filtersToQuery({ ...inbox.filters, ...over }) })
const query = computed(() => filtersToQuery(inbox.filters))
const activeQuery = computed(() => (inbox.filters.q ?? '').trim())
watch(() => inbox.filters.q, (q) => {
  if (searchTimer !== undefined) return
  const next = q ?? ''
  if (next.trim() !== searchText.value.trim()) searchText.value = next
})
const onSearch = (v: string) => {
  searchText.value = v
  clearTimeout(searchTimer)
  searchTimer = setTimeout(() => { searchTimer = undefined; set({ q: v }, true) }, 250)
}
const submitSearch = () => {
  clearTimeout(searchTimer); searchTimer = undefined
  if (searchText.value.trim() === activeQuery.value) { void inbox.loadList(); return }
  set({ q: searchText.value }, true)
}
const clearSearch = () => { clearTimeout(searchTimer); searchTimer = undefined; searchText.value = ''; set({ q: '' }, true) }
onBeforeUnmount(() => { clearTimeout(searchTimer); searchTimer = undefined })
const albumName = computed(() => { const a = inbox.proposals.find((p) => p.album.id === inbox.filters.album || p.album.current_id === inbox.filters.album)?.album; return a ? `${a.title} · ${a.artist}` : `Album ${inbox.filters.album}` })
const cover = (p: ProposalSummary) => albumCoverUrl(p.album.current_id, p.album.cover_v)
const second = (p: ProposalSummary) => [p.album.artist, [...new Set((p.fields ?? []).map((f) => opLabel(f as Op)))].join(', ') || summaryText(p.summary)].filter(Boolean).join(' · ')
const pill = (p: ProposalSummary) => inbox.filters.state === 'all' || (p.state === 'pending' && p.changes_requested)
function syncSelected() {
  if (props.selected) {
    const idx = inbox.proposals.findIndex((p) => p.id === props.selected)
    if (idx >= 0) { row.value = idx; lastOpen.value = idx }
  } else if (row.value >= inbox.proposals.length) {
    row.value = inbox.proposals.length - 1
  }
}
watch([() => props.selected, () => inbox.proposals], syncSelected, { immediate: true })
const open = (p: ProposalSummary) => router.push({ path: `/inbox/${p.id}`, query: query.value })
function scrollProposal(proposalId: number) {
  void nextTick(() => root.value?.querySelector<HTMLElement>(`a[data-proposal-id="${proposalId}"]`)?.closest('.ib-row')?.scrollIntoView?.({ block: 'nearest' }))
}
function step(delta: -1 | 1): boolean {
  const openIndex = props.selected ? inbox.proposals.findIndex((p) => p.id === props.selected) : -1
  const res = stepList(inbox.proposals, delta, { openIndex, cursor: row.value, lastOpenIndex: lastOpen.value, switchOpen: !!props.selected })
  if (!res) return false
  blurInside(root.value)
  row.value = res.index
  if (res.open) void open(res.item).then((fail) => { if (fail) syncSelected() })
  scrollProposal(res.item.id)
  return true
}
function openRow(): boolean {
  const p = inbox.proposals[row.value]
  if (!p) return false
  void open(p)
  return true
}
function clearRow(): boolean {
  if (row.value < 0) return false
  row.value = -1
  return true
}
function focusRow(proposalId: number): boolean {
  const link = root.value?.querySelector<HTMLElement>(`a[data-proposal-id="${proposalId}"]`)
  if (!link) return false
  link.scrollIntoView?.({ block: 'nearest' }); link.focus({ preventScroll: true }); return true
}
defineExpose({ focusRow, focusSearch: () => searchEl.value?.focus(), step, openRow, clearRow })
</script>

<template>
  <section ref="root" class="win" aria-labelledby="ib-h">
    <div class="tb">
      <RouterLink v-if="phone" class="wbtn" to="/library" aria-label="Back to the library" title="Library"><Icon name="back" /></RouterLink>
      <h1 id="ib-h">Inbox</h1><span class="stripes"></span>
      <RouterLink class="wbtn txt fdbtn" to="/inbox/memory"><span class="fd" aria-hidden="true"><span class="fd-disk"></span><span class="fd-face"></span></span><LibTip title="Memory" :note="inboxNotes.memory">Memory</LibTip></RouterLink>
    </div>
    <div class="top pad">
      <SearchField ref="searchEl" :model-value="searchText" label="Search the inbox" :placeholder="phone ? 'Album, artist or field' : 'Search'" @update:model-value="onSearch" @submit="submitSearch" @clear="clearSearch" />
    </div>
    <Rotary color="grey" :options="states" :model-value="inbox.filters.state" label="State" knob-verb="Change the state" @update:model-value="set({ state: $event })" />
    <div class="ib-filters">
      <PickMenu label="Agent" :options="agentOptions" :value="inbox.filters.connection ?? 0" @pick="(id) => set({ connection: id || null })" />
      <PickMenu label="Kind" :options="kinds" :value="inbox.filters.kind" @pick="(id) => set({ kind: id })" />
      <span v-if="inbox.filters.album" class="ib-chip"><span class="ell">{{ albumName }}</span><button type="button" class="link" aria-label="Show every album" @click="set({ album: null })">Every album</button></span>
    </div>
    <div v-if="inbox.listError" class="pad col g8 ib-list-err" role="alert"><p class="bad-text">{{ inbox.listError }}</p><div class="line g8"><button type="button" class="key sm" :disabled="inbox.listLoading" @click="inbox.retryList()">Retry</button></div></div>
    <div v-if="!inbox.listLoading && inbox.proposals.length === 0 && !inbox.listError" class="empty">
      <h2>{{ activeQuery ? 'No matches' : inbox.filters.state === 'pending' ? 'Nothing to review' : 'No proposals' }}</h2>
      <p>{{ activeQuery ? `Nothing matches "${activeQuery}".` : 'Proposals from a connected agent show here. Connect one on Status.' }}</p>
      <button v-if="activeQuery" type="button" class="key sm" @click="clearSearch">Clear search</button>
    </div>
    <ul v-else class="rows ib-rows" aria-label="Proposals">
      <li v-for="(p, n) in inbox.proposals" :key="p.id" class="row ib-row" :class="{ cur: selected === p.id, kc: n === row }">
        <Cover :url="cover(p)" :size="phone ? 62 : 46" />
        <RouterLink class="two plain" :data-proposal-id="p.id" :to="{ path: `/inbox/${p.id}`, query }" :aria-current="selected === p.id ? 'page' : undefined">
          <span class="ttl"><span class="ell">{{ p.album.title }}</span></span><span class="sub ell">{{ second(p) }}</span><span class="sub ell t3">{{ p.connection.name }} · {{ finishedAt(p.updated_at, now) }}</span>
        </RouterLink>
        <span class="col g4 r"><span v-if="p.confidence != null" class="lcd ib-sure num" :aria-label="`Confidence ${p.confidence}%`"><LibTip title="Confidence" :note="inboxNotes.confidence">{{ p.confidence }}%</LibTip></span><span v-if="pill(p)" class="pill" :class="stateClass(p.state, p.changes_requested)">{{ stateWord(p) }}</span></span>
      </li>
      <li v-if="inbox.next !== null" class="ib-more"><ScrollMore :load="inbox.moreList" :count="inbox.proposals.length" :busy="inbox.listLoading || !!inbox.listError" /></li>
    </ul>
  </section>
</template>

<style scoped>
.rs .pad, .rs .ib-more { flex: none; padding: 14px; }
.rs .ib-filters { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; padding: 10px 14px; border-bottom: 1px solid var(--ink); }
.rs .ib-rows { flex: 1; min-height: 0; margin: 0; padding: 0; list-style: none; overflow-y: auto; scrollbar-width: thin; }
.rs .ib-row { position: relative; flex: none; grid-template-columns: 46px minmax(0, 1fr) auto; }
.rs .ib-row .two { gap: 2px; } .rs .ib-row .two::after { content: ""; position: absolute; inset: 0; }
.rs .ib-sure { flex: none; display: inline-flex; align-items: center; justify-content: center; min-width: 48px; height: 24px; padding: 0 6px; font: 400 15px/1 var(--disp); }
.rs .ib-chip { display: inline-flex; align-items: center; gap: 10px; max-width: 100%; min-height: 32px; padding: 0 10px; background: var(--win-2); border: 1px solid var(--ink); border-radius: 4px; font-size: 13px; }
@media (max-width: 719px) { .rs .ib-rows { scrollbar-width: none; } .rs .ib-row { grid-template-columns: 62px minmax(0, 1fr) auto; min-height: 88px; padding: 10px 12px; } .rs .ib-row .two { gap: 3px; } }
</style>
