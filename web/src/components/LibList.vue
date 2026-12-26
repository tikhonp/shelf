<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import type { LibraryAlbum } from '../api/types'
import { usePhone, usePopup } from '../lib/async'
import { albumCoverUrl } from '../lib/covers'
import { count } from '../lib/format'
import { blurInside, stepList } from '../lib/keys'
import { libraryTape } from '../lib/quality'
import { sourceWords } from '../lib/source'
import { isGuide, issueName, releaseTypeName } from '../lib/tags'
import { useBulk } from '../stores/bulk'
import { useDownloads } from '../stores/downloads'
import { useLibrary, type LibrarySort } from '../stores/library'
import Cover from './Cover.vue'
import Icon from './Icon.vue'
import Rotary from './Rotary.vue'
import ScrollMore from './ScrollMore.vue'
import SearchField from './SearchField.vue'

interface FilterEntry { label: string; filter: string; folder?: string; source?: string; type?: string; count: number }

const props = defineProps<{ current?: number }>()
const emit = defineEmits<{ upload: [] }>()
const phone = usePhone(), library = useLibrary(), bulk = useBulk(), downloads = useDownloads(), route = useRoute(), router = useRouter()
const showSource = computed(() => !!downloads.enabled || (library.filters?.sources.length ?? 0) > 0 || library.albums.some((a) => !!a.source.id))
const menu = ref(false), pop = ref<HTMLElement>(), root = ref<HTMLElement>(), searchEl = ref<InstanceType<typeof SearchField>>(), row = ref(library.listCursor), lastOpen = ref(0)
const sorts: { id: LibrarySort; label: string }[] = [{ id: 'album', label: 'Album' }, { id: 'artist', label: 'Artist' }, { id: 'year', label: 'Year' }, { id: 'added', label: 'Added' }]

const filterName = computed(() =>
  library.folder || (library.type ? releaseTypeName(library.type) : library.source === 'none' ? 'No known source' : library.source ? (library.filters?.sources.find((s) => s.id === library.source)?.name ?? library.source) : ({ all: 'All albums', issues: 'Has issues', no_mbid: 'No MusicBrainz ID' }[library.filter] ?? issueName(library.filter))),
)
const filterGroups = computed(() => {
  const f = library.filters; if (!f) return []
  const kinds = (g: boolean) => f.kinds.filter((k) => isGuide(k.name) === g && k.albums > 0).map<FilterEntry>((k) => ({ label: issueName(k.name), filter: k.name, count: k.albums }))
  return [
    { name: 'Show', entries: [{ label: 'All albums', filter: 'all', count: f.albums }, { label: 'Has issues', filter: 'issues', count: f.issues }] },
    { name: 'Issues', entries: kinds(false) },
    { name: 'Guide', entries: [...kinds(true), { label: 'No MusicBrainz ID', filter: 'no_mbid', count: f.no_mbid }] },
    { name: 'Sources', entries: f.sources.length ? [...f.sources.map<FilterEntry>((s) => ({ label: s.name, filter: 'all', source: s.id, count: s.albums })), ...(f.no_source > 0 ? [{ label: 'No known source', filter: 'all', source: 'none', count: f.no_source }] : [])] : [] },
    { name: 'Release type', entries: f.types.map<FilterEntry>((t) => ({ label: releaseTypeName(t.name), filter: 'all', type: t.name, count: t.albums })) },
    { name: 'Folders', entries: f.folders.map<FilterEntry>((d) => ({ label: d.name, filter: 'all', folder: d.name, count: d.albums })) },
  ].filter((g) => g.entries.length)
})
const isOn = (e: FilterEntry) => e.filter === library.filter && (e.folder ?? '') === library.folder && (e.source ?? '') === library.source && (e.type ?? '') === library.type
const pickFilter = (e: FilterEntry) => { library.setFilter(e.filter, e.folder, e.source, e.type); menu.value = false }
usePopup(menu, (t) => !!pop.value?.contains(t) || !!(t as HTMLElement | null)?.closest('.srcbtn'), (byEsc) => { menu.value = false; if (byEsc) root.value?.querySelector<HTMLElement>('.srcbtn')?.focus() }, () => pop.value?.querySelector('button')?.focus())

const firstIndex = computed(() => library.index && !library.index.ready && !library.albums.length)
const none = computed(() => !library.loading && !library.error && !library.albums.length && !firstIndex.value)
const noneWords = computed(() => { const q = library.appliedQuery; return q ? (library.filtering ? `Nothing under ${filterName.value} matches "${q}".` : `Nothing matches "${q}".`) : library.filtering ? `Nothing under ${filterName.value}.` : 'The music folder holds no albums.' })

watch([() => props.current, () => library.albums], () => {
  if (props.current) {
    const idx = library.albums.findIndex((a) => a.id === props.current)
    if (idx >= 0) { row.value = idx; lastOpen.value = idx }
  } else if (row.value >= library.albums.length) {
    row.value = library.albums.length - 1
  }
}, { immediate: true })
const open = (a: LibraryAlbum) => router.push({ name: 'album', params: { id: a.id }, query: library.appliedQuery ? { q: library.appliedQuery } : undefined })
function step(by: -1 | 1, switchOpen: boolean): boolean {
  const openIndex = props.current ? library.albums.findIndex((a) => a.id === props.current) : -1
  const res = stepList(library.albums, by, { openIndex, cursor: row.value, lastOpenIndex: lastOpen.value, switchOpen })
  if (!res) return false
  blurInside(root.value)
  row.value = res.index
  if (res.open) void open(res.item)
  void nextTick(() => root.value?.querySelector<HTMLElement>('.lib-list .row.kc')?.scrollIntoView?.({ block: 'nearest' }))
  return true
}
function clearRow(): boolean {
  if (row.value < 0) return false
  row.value = -1
  return true
}
defineExpose({
  focusSearch: () => searchEl.value?.focus(), toggleFilter: () => (menu.value = !menu.value), step, clearRow,
  rowAlbumId: () => library.albums[row.value]?.id ?? null,
  openRow: () => { const a = library.albums[row.value]; if (!a) return false; void open(a); return true },
  pickRow: () => { const a = library.albums[row.value]; if (!a) return false; bulk.selecting = true; bulk.toggle(a.id); return true },
})
const albumRows = computed(() => library.albums.map((a) => ({
  a,
  tape: libraryTape(a.quality),
  cover: albumCoverUrl(a.id, a.cover_v),
  line: [a.artist, a.year || ''].filter(Boolean).join(' · '),
  lit: a.lamp && a.issues.some((i) => !isGuide(i.kind)),
})))
const syncRouteQuery = (text: string) => {
  if (route.name !== 'library' && route.name !== 'album') return
  const next = text.trim(), cur = typeof route.query.q === 'string' ? route.query.q : undefined
  if ((next || undefined) === cur) return
  const { q: _q, ...rest } = route.query
  void router.replace({ query: next ? { ...rest, q: next } : rest })
}
const submitSearch = () => { syncRouteQuery(library.query); void library.load() }
const clearSearch = () => { syncRouteQuery(''); void library.clearSearch() }
const asked = () => (typeof route.query.q === 'string' ? route.query.q : undefined)
const queryDiffers = (q: string) => q.trim() !== library.query.trim() || q.trim() !== library.appliedQuery
watch(() => library.appliedQuery, syncRouteQuery)
watch(asked, (q) => {
  if (q === undefined) { if ((route.name === 'library' || route.name === 'album') && library.appliedQuery) syncRouteQuery(library.appliedQuery); return }
  if (!queryDiffers(q)) return
  library.query = q
  void library.load()
})
const albumList = () => root.value?.querySelector<HTMLElement>('.lib-list, .list-phone')
onMounted(() => {
  const q = asked()
  if (q !== undefined && queryDiffers(q)) {
    library.query = q
    void Promise.allSettled([library.load(), library.loadFilters(), library.loadIndex()])
  } else {
    if (q === undefined && library.appliedQuery) syncRouteQuery(library.appliedQuery)
    void library.ensureLoaded()
  }
  void nextTick(() => { const el = albumList(); if (el) el.scrollTop = library.listScroll })
})
onBeforeUnmount(() => {
  library.listScroll = albumList()?.scrollTop ?? 0
  library.listCursor = row.value
  library.cancelSearch()
})
</script>

<template>
  <section ref="root" class="win" aria-labelledby="lib-t">
    <div class="tb">
      <h1 id="lib-t">Library</h1>
      <RouterLink v-if="!phone" class="wbtn txt" to="/library/playlists">Playlists</RouterLink>
      <span class="stripes"></span>
      <span v-if="library.index?.indexing" class="led run blink" title="Indexing"></span>
      <button v-if="phone" type="button" class="wbtn txt srcbtn" :aria-expanded="menu" aria-haspopup="menu" :aria-label="`Filter: ${filterName}`" @click="menu = !menu"><span class="ell name">{{ filterName }}</span><Icon name="chevron" class="chev" /></button>
      <slot name="caps" />
    </div>
    <div class="top pad">
      <SearchField ref="searchEl" :model-value="library.query" label="Search the library" :placeholder="phone ? 'Album or artist' : 'Search'" @update:model-value="library.search($event)" @submit="submitSearch" @clear="clearSearch">
        <template #after>
          <RouterLink v-if="phone" class="key tall playlists" to="/library/playlists">Playlists</RouterLink>
          <button v-else type="button" class="key srcbtn tall" :aria-expanded="menu" aria-haspopup="menu" :aria-label="`Filter: ${filterName}`" @click="menu = !menu"><span class="ell">{{ filterName }}</span><Icon name="chevron" /></button>
        </template>
      </SearchField>
      <div v-if="menu" ref="pop" class="pop filter-pop" role="menu" aria-label="Filter">
        <template v-for="g in filterGroups" :key="g.name">
          <div class="pop-h">{{ g.name }}</div>
          <button v-for="e in g.entries" :key="e.label" type="button" role="menuitemradio" :aria-checked="isOn(e)" :class="{ hl: isOn(e) }" @click="pickFilter(e)">
            <span class="ck"><Icon v-if="isOn(e)" name="check" /></span><span class="ell">{{ e.label }}</span><span class="hint num">{{ e.count.toLocaleString('en-US') }}</span>
          </button>
        </template>
      </div>
    </div>
    <Rotary color="grey" :options="sorts" :model-value="library.sort" label="Sort by" knob-verb="Change the sort" @update:model-value="library.setSort($event)" />

    <div v-if="firstIndex" class="state"><div class="lcd tight"><div class="line g10"><span class="lcd-big num">{{ library.index?.read ?? 0 }}</span><span class="lcd-l">FILES READ</span></div></div><p class="t2 center">Shelf is reading the music folder for the first time. Albums appear here when it ends.</p></div>
    <div v-else-if="library.error" class="state"><p class="bad-text">{{ library.error }}</p><button type="button" class="key block" @click="library.load()">Try again</button></div>
    <div v-else-if="none" class="state"><div class="lcd lcd-state"><div class="lcd-big">NO ALBUMS</div><div v-if="library.filtering" class="lcd-l">FILTER: {{ filterName.toUpperCase() }}</div></div><p class="t2 center">{{ noneWords }}</p><button v-if="library.filtering || library.appliedQuery" type="button" class="key block" @click="library.clear()">Clear filter and search</button><button v-else type="button" class="key sun block" @click="emit('upload')"><Icon name="upload" size="s" />Upload album</button></div>

    <div v-else-if="phone" class="rows list-phone" role="list" aria-label="Albums">
      <div v-for="{ a, tape, cover, line, lit } in albumRows" :key="a.id" class="row lib-prow" role="listitem">
        <Cover :url="cover" :size="62" />
        <button type="button" class="lib-open two" @click="open(a)"><span class="ttl"><span class="ell">{{ a.title }}</span></span><span class="sub ell">{{ line }} · {{ count(a.tracks, 'track') }}</span><span class="q"><span class="stk" :class="tape.cls">{{ tape.text }}</span><span v-if="a.source.name" class="sub">{{ a.source.name }}</span></span></button>
        <span v-if="lit" class="led iss" role="img" aria-label="Has issues"></span>
      </div>
      <ScrollMore v-if="library.hasMore" class="more" :load="library.more" :count="library.albums.length" :busy="library.loading" />
    </div>

    <div v-else class="lib-list" role="grid" aria-label="Albums">
      <div class="lib-h top-h">
        <span class="num">{{ bulk.selecting ? `${bulk.count.toLocaleString('en')} selected` : count(library.total, 'album') }}</span>
        <label v-if="bulk.selecting" class="low pick-all"><input class="lib-ck" type="checkbox" :checked="bulk.all" @change="bulk.toggleAll()" />Select all {{ library.total.toLocaleString('en') }}</label>
      </div>
      <div class="row thead g-lib" :class="{ pick: bulk.selecting, 'no-src': !showSource }" role="row">
        <span v-if="bulk.selecting"></span><span role="columnheader"><span class="sr">Cover</span></span><span role="columnheader">Album</span>
        <span role="columnheader" class="lib-w">Artist</span><span role="columnheader" class="lib-w">Year</span><span role="columnheader" class="r lib-w">Tracks</span>
        <span role="columnheader">Quality</span><span v-if="showSource" role="columnheader" class="lib-w">Source</span><span role="columnheader"><span class="sr">Issues</span></span>
      </div>
      <div v-for="({ a, tape, cover, line, lit }, n) in albumRows" :key="a.id" class="row g-lib" :class="{ cur: a.id === current, kc: n === row, pick: bulk.selecting, 'no-src': !showSource }" role="row">
        <input v-if="bulk.selecting" class="lib-ck" type="checkbox" :checked="bulk.has(a.id)" :aria-label="`Select ${a.title}`" @change="bulk.toggle(a.id)" />
        <Cover :url="cover" :size="46" />
        <button type="button" class="lib-open two" @click="open(a)"><span class="ttl"><span class="ell">{{ a.title }}</span></span><span class="sub ell lib-n">{{ line }}</span></button>
        <span class="sub ell lib-w">{{ a.artist }}</span><span class="t2 num sm lib-w">{{ a.year || '' }}</span><span class="t2 num sm r lib-w">{{ a.tracks }}</span>
        <span class="lib-q"><span class="stk" :class="tape.cls">{{ tape.text }}</span><span class="sub num lib-n">{{ [a.source.name, count(a.tracks, 'track')].filter(Boolean).join(' · ') }}</span></span>
        <span v-if="showSource" class="sub ell lib-w lib-src" :title="a.source.id ? sourceWords(a.source) : 'No known source'">{{ a.source.name || '—' }}</span>
        <span v-if="lit" class="led iss" role="img" aria-label="Has issues"></span>
      </div>
      <div v-if="library.hasMore" class="more"><ScrollMore :load="library.more" :count="library.albums.length" :busy="library.loading" /></div>
    </div>
  </section>
</template>

<style scoped>
.rs .list { container: albums / inline-size; }
.rs .top .playlists { padding-inline: 10px; }
.rs .top { position: relative; } .rs .top .srcbtn { max-width: 170px; }
.rs .filter-pop { top: 66px; left: 14px; right: 14px; max-height: min(520px, calc(100dvh - 180px)); overflow-y: auto; scrollbar-width: thin; }
.rs .top-h { border-top: 0; } .rs .pick-all { display: inline-flex; align-items: center; gap: 8px; min-height: 30px; cursor: pointer; }
.rs .tb .srcbtn { flex: 0 1 auto; min-width: 0; }
.rs .name { max-width: 190px; }
.rs .state { flex: 1; display: flex; flex-direction: column; gap: 12px; padding: 12px; border-top: 1px solid var(--ink); }
/* Browser anchoring can move the restored scroll position as offscreen rows render. */
.rs .list-phone { flex: 1; min-height: 0; overflow-y: auto; overflow-anchor: none; scrollbar-width: none; }
.rs .lib-prow .two { gap: 3px; } .rs .lib-prow .q { display: flex; align-items: center; gap: 8px; margin-top: 4px; }
.rs .more { padding: 12px; } .rs .list-phone .more { width: calc(100% - 24px); margin: 12px; padding: 0; }
@container albums (max-width: 540px) {
  .rs .tb::before, .rs .tb::after { display: none; }
  .rs .tb { gap: 8px; } .rs .tb .stripes { min-width: 0; }
  .rs .tb :deep(.wbtn.txt) { padding-inline: 6px; }
  .rs .tb :deep(.wbtn)::after { inset: -6px -3px; }
}
@container albums (max-width: 450px) {
  .rs #lib-t { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
}
@container albums (max-width: 365px) {
  .rs .tb { padding-inline: 6px; gap: 6px; } .rs .tb > a { margin-right: auto; }
  .rs .tb .stripes, .rs .top :deep(.slash) { display: none; }
  .rs .tb :deep(.wbtn.txt) { padding-inline: 3px; letter-spacing: normal; }
  .rs .top :deep(.field:has(button) > svg) { display: none; }
  .rs .top :deep(.field) { gap: 2px; padding-inline: 8px 2px; }
  .rs .top .srcbtn { max-width: 50%; padding-inline: 8px; gap: 4px; }
}
@media (max-width: 719px) { .rs .filter-pop { top: 6px; left: 8px; right: 8px; max-height: calc(100dvh - 180px); } }
@media (max-width: 480px) { .rs .has-inbox .tb { gap: 6px; } .rs .has-inbox .tb .stripes { display: none; } .rs .has-inbox .tb #lib-t { margin-right: auto; } .rs .has-inbox .tb .srcbtn { gap: 5px; padding: 0 7px; } }
@media (max-width: 360px) { .rs .tb { gap: 6px; } .rs .tb .stripes { display: none; } .rs .tb #lib-t { margin-right: auto; } .rs .tb .srcbtn { gap: 5px; padding: 0 7px; } }
@media (max-width: 340px) { .rs .has-inbox .tb #lib-t { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); white-space: nowrap; } .rs .has-inbox .tb .srcbtn { margin-right: auto; } }
</style>
