<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, provide, ref, watch } from 'vue'
import { onBeforeRouteLeave, onBeforeRouteUpdate, RouterLink, useRoute, useRouter } from 'vue-router'
import { errorText } from '../api/client'
import Icon from '../components/Icon.vue'
import Modal from '../components/Modal.vue'
import PlaylistText from '../components/PlaylistText.vue'
import PlaylistGroup, { groupCtxKey } from '../components/PlaylistGroup.vue'
import { usePhone } from '../lib/async'
import { blurActiveInput, blurInside, useKeys } from '../lib/keys'
import { useLibrary } from '../stores/library'
import { usePlaylists, labels, newGroup, newRule, type Group, type Rule } from '../stores/playlists'
import '../styles/playlists.css'

const store = usePlaylists(), library = useLibrary(), route = useRoute(), router = useRouter()
const base = '/library/playlists', phone = usePhone(), go = (to = '') => router.push(base + to)
const id = computed(() => route.name === 'playlist-new' ? 'new' : String(route.params.id ?? ''))
const session = computed(() => store.session), draft = computed(() => store.draft)
const canSave = computed(() => store.dirty && store.page?.writable && !session.value?.conflict && !store.busy)
const picker = ref<HTMLInputElement>(), list = ref<HTMLElement>(), search = ref<HTMLInputElement>(), body = ref<HTMLElement>(), exportButton = ref<HTMLButtonElement>(), previewTitle = ref<HTMLElement>()
const expanded = ref(''), groupId = ref(''), source = ref(false), importError = ref('')
const prompt = ref<{ title: string; message: string; action: string; cancel?: string; kind?: 'leave' | 'saved' }>()
let finish: ((answer: boolean) => void) | undefined, operation = 0, timer: ReturnType<typeof setTimeout> | undefined
const personalFields = new Set(['rating', 'loved', 'lastPlayed', 'playCount'])
const stats = computed(() => {
  let count = 0, personal = !!draft.value && personalFields.has(draft.value.sort ?? '')
  const walk = (n: Group | Rule) => 'group' in n ? n.children.forEach(walk) : (count++, personal ||= personalFields.has(n.field))
  if (draft.value) walk(draft.value.root); return { count, personal }
})
const canOrder = computed(() => draft.value?.sort && draft.value.sort !== 'random'), filename = computed(() => session.value?.filename.replace(/\.nsp$/i, '') ?? '')
const fieldErr = (f: string) => store.problem?.field === f ? store.problem.message : '', listVisible = () => !id.value || !!list.value?.offsetWidth
const status = computed(() => {
  const c = session.value?.conflict
  if (c) return { text: c === 'missing' ? 'File no longer exists.' : 'File changed on disk.' }
  if (store.problem) return { text: store.problem.message, bad: true }
  const text = store.saving ? 'Saving…' : store.dirty ? 'Unsaved changes' : !store.notice?.scan ? store.notice?.text : ''
  return text ? { text } : undefined
})
const setOpt = (k: 'sort' | 'order', e: Event) => { const d = draft.value!, v = (e.target as HTMLSelectElement).value; if (v) d[k] = v; else delete d[k]; if (k === 'sort' && !canOrder.value) delete d.order }
const changeLimit = (e: Event) => { const v = (e.target as HTMLInputElement).value; if (!v) delete draft.value!.limit; else draft.value!.limit = /^\d+$/.test(v) && Number.isSafeInteger(+v) ? +v : v }
function findGroup(node: Group, target: string, path = '1'): { node: Group; path: string }[] {
  if (node.id === target) return [{ node, path }]
  for (const [i, c] of node.children.entries()) {
    if (!('group' in c)) { if (c.id === target) return [{ node, path }]; continue }
    const match = findGroup(c, target, `${path}.${i + 1}`); if (match.length) return [{ node, path }, ...match]
  }
  return []
}
const trail = computed(() => { const r = draft.value?.root; const found = r && groupId.value ? findGroup(r, groupId.value) : []; return found.length ? found : r ? [{ node: r, path: '1' }] : [] })
const group = computed(() => trail.value.at(-1))
const focus = async (target: string, sel = 'select,button,input') => { await nextTick(); const el = document.getElementById(target); (sel ? el?.querySelector<HTMLElement>(sel) : el)?.focus() }
const enter = (target: string) => { groupId.value = target; expanded.value = ''; void focus(target, store.editable ? undefined : '') }
function add(parent: Group, isGroup: boolean) {
  if (stats.value.count >= 200) return
  const item = isGroup ? newGroup() : newRule(); parent.children.push(item)
  if ('group' in item) enter(item.id); else { expanded.value = phone.value ? item.id : ''; void focus(item.id, 'select') }
}
async function remove(parent: Group, i: number) {
  const node = parent.children[i]!
  if ('group' in node && node.children.length && !await ask('Remove group', 'Remove this group and all its rules?', 'Remove')) return
  parent.children.splice(i, 1); await focus(parent.children[i]?.id ?? parent.id)
}
provide(groupCtxKey, { expanded, full: computed(() => stats.value.count >= 200), enter, add, remove, toggle: k => { expanded.value = expanded.value === k ? '' : k } })
const answer = (ok: boolean) => { const r = finish; finish = undefined; prompt.value = undefined; r?.(ok) }
const ask = (title: string, message: string, action: string, extra?: { cancel?: string; kind?: 'leave' }) => (answer(false), prompt.value = { title, message, action, ...extra }, new Promise<boolean>(r => { finish = r }))
const confirmLeave = () => store.busy ? false : !store.dirty || ask('Leave editor', canSave.value ? 'Save changes before leaving?' : 'Discard changes before leaving?', 'Discard', { kind: 'leave', cancel: 'Keep editing' })
onBeforeRouteLeave(confirmLeave); onBeforeRouteUpdate((to, from) => to.path === from.path || confirmLeave())
const unload = (e: BeforeUnloadEvent) => { if (store.dirty) { e.preventDefault(); e.returnValue = '' } }
const remember = () => { if (list.value?.offsetWidth) store.scroll = list.value.scrollTop }
const refresh = async () => { await store.list(); await nextTick(); if (list.value) list.value.scrollTop = store.scroll }
watch(() => store.query, () => { clearTimeout(timer); timer = setTimeout(refresh, 200) })
watch(id, async v => {
  operation++; importError.value = ''
  if (!v) void refresh(); else if (store.page) store.cursor = store.page.files.findIndex(f => f.id === v)
  if (!v || v === 'new' || session.value?.file.id !== v) await store.open(v)
}, { immediate: true })
watch(session, () => { expanded.value = ''; groupId.value = ''; source.value = !!session.value?.file.status })
const showExport = async () => { source.value = true; await nextTick(); if (body.value) body.value.scrollTop = 0; (exportButton.value && !exportButton.value.disabled ? exportButton.value : previewTitle.value)?.focus() }
onMounted(() => { window.addEventListener('beforeunload', unload); if (id.value) void refresh(); void library.ensureGenres() })
onBeforeUnmount(() => { window.removeEventListener('beforeunload', unload); clearTimeout(timer); operation++; remember(); answer(false); store.leave() })
async function create(file?: File) {
  importError.value = ''; const gen = ++operation
  try {
    const imported = file ? await store.importFile(file) : undefined
    if (gen !== operation || (id.value === 'new' ? !await confirmLeave() : await go('/new')) || id.value !== 'new') return
    if (imported) store.load(imported, file); else store.blank()
  } catch (e) { if (gen === operation) importError.value = errorText(e) }
}
const pick = () => { const f = picker.value?.files?.[0]; if (picker.value) picker.value.value = ''; if (f) void create(f) }
async function save(leaving = false) {
  if (store.busy) return
  const ok = await store.save(), file = session.value?.file
  if (ok && leaving && file && (file.warning || file.scan === 'unconfigured' || file.scan === 'queue_failed')) {
    // Keep the navigation pending so the next editor cannot hide this result.
    prompt.value = { title: 'Save result', kind: 'saved', action: 'Continue', message: `${file.filename} · ${[store.notice?.text, file.warning].filter(Boolean).join(' ')}` }; return
  }
  if (leaving) answer(ok)
  if (ok) { if (!leaving && id.value !== store.active) await router.replace(`${base}/${store.active}`); return }
  const p = store.problem
  if (p?.node_id) {
    source.value = false; groupId.value = (draft.value && findGroup(draft.value.root, p.node_id).at(-1)?.node.id) ?? ''
    expanded.value = phone.value ? p.node_id : ''; await focus(p.node_id, p.field === 'value' ? '[aria-invalid=true],input' : 'button,select')
  } else if (p?.field) { source.value = false; await focus('pl-' + p.field, '') }
}
const reload = async () => { if (!store.dirty || await ask('Reload file', 'Discard this draft and reload from disk?', 'Reload')) await store.open(id.value) }
const cancelCopy = async () => { if (!store.modified || await ask('Discard copy', 'Discard changes to this copy?', 'Discard', { cancel: 'Keep copy' })) store.cancelCopy() }
function step(n: number) {
  const rows = store.page?.files
  if (!rows?.length || !listVisible()) return false
  blurInside(list.value); store.cursor = Math.min(rows.length - 1, Math.max(0, store.cursor + n))
  list.value?.querySelectorAll('button.pl-file')[store.cursor]?.scrollIntoView?.({ block: 'nearest' })
}
const escape = () => store.busy ? false : blurActiveInput() ? undefined
  : source.value && draft.value ? void (source.value = false) : expanded.value ? void (expanded.value = '')
  : trail.value.length > 1 ? enter(trail.value.at(-2)!.node.id) : store.backup ? void cancelCopy() : id.value ? void go() : false
useKeys([
  { key: 's', mod: true, inInput: true, run: () => { if (canSave.value) void save() } },
  { key: 'Escape', inInput: true, run: escape }, { key: 'ArrowDown', run: () => step(1) }, { key: 'ArrowUp', run: () => step(-1) },
  { key: 'Enter', run: e => { const item = (e.target as HTMLElement)?.tagName !== 'SUMMARY' && listVisible() ? store.page?.files[store.cursor] : undefined; return item ? void go('/' + item.id) : false } },
  { key: '/', run: () => search.value?.offsetWidth ? search.value.focus() : false },
], { allowPhone: true })
</script>
<template>
  <main class="pl-main" :class="{ 'pl-open': id }">
    <section class="win pl-list" aria-labelledby="playlist-title">
      <div class="tb">
        <h1 id="playlist-title">Playlists</h1>
        <RouterLink class="wbtn txt" :to="{ name: 'library', query: { q: library.appliedQuery || undefined } }">Albums</RouterLink>
        <span class="stripes"></span>
      </div>
      <div class="pl-tools">
        <div class="pl-line">
          <button type="button" class="key sun" :disabled="store.busy" @click="create()">New</button><button type="button" class="key" :disabled="store.busy" @click="picker?.click()">Import</button>
          <input ref="picker" hidden type="file" accept=".nsp,application/json" aria-label="Import a playlist" @change="pick" />
        </div>
        <p v-if="importError" class="bad-text" role="alert">{{ importError }}</p>
        <input ref="search" v-model="store.query" type="search" aria-label="Search playlists" placeholder="Search playlists" />
        <span v-if="store.page" class="t2 mono ell" :title="store.page.folder">{{ store.page.folder }}/</span>
        <p v-if="store.page && !store.page.writable" class="t2">This folder is read-only. You can still export drafts.</p>
      </div>
      <div ref="list" class="pl-files" @scroll.passive="remember">
        <div v-if="store.listError" class="pad" role="alert">{{ store.listError }} <button class="key" @click="refresh">Retry</button></div>
        <template v-else>
          <button v-for="(file, i) in store.page?.files" :key="file.id" v-memo="[file.name, file.filename, file.status, id === file.id, store.cursor === i]" class="pl-file" :aria-current="id === file.id ? 'page' : undefined" :class="{ kc: store.cursor === i }" @click="go('/' + file.id)">
            <strong>{{ file.name }}</strong><span class="mono t2">{{ file.filename }}</span>
            <span v-if="file.status" class="pl-state"><span class="led bad"></span>{{ file.status === 'oversize' ? 'Unsupported' : file.status }}</span>
          </button>
          <div v-if="store.loading" class="pad t2" role="status">Reading playlists…</div>
          <div v-else-if="!store.page?.total" class="pad t2">{{ store.query ? 'No matching playlists.' : 'No playlists here yet. Choose New or Import.' }}</div>
          <button v-else-if="store.page && store.page.files.length < store.page.total" class="key" @click="store.list(true)">Load more</button>
        </template>
      </div>
      <div v-if="!id && (store.notice?.text || store.notice?.warning)" class="pl-bar">
        <div class="grow" role="status"><div class="ell" :title="store.notice.file">{{ store.notice.file }}</div>{{ store.notice.text }} {{ store.notice.warning }}</div>
        <button v-if="store.retry" class="key" :disabled="store.busy" @click="store.retryScan">Retry scan</button>
      </div>
    </section>
    <section v-if="id" class="win pl-editor" aria-label="Playlist editor">
      <div class="tb">
        <button type="button" class="wbtn pl-back" aria-label="Back to playlists" @click="go()"><Icon name="back" /></button>
        <h2 class="ell">{{ draft?.name || filename || 'Playlist' }}</h2><span class="stripes"></span>
        <button v-if="draft" class="wbtn txt" :aria-pressed="source" @click="source ? source = false : showExport()">{{ source ? 'Rules' : '.nsp' }}</button>
        <button type="button" class="wbtn pl-close" aria-label="Close the editor" @click="go()"><Icon name="close" /></button>
      </div>
      <div v-if="store.readerError" class="pad bad-text" role="alert">{{ store.readerError }} <button class="key" @click="reload">Reload</button></div>
      <div v-else-if="!session" class="pad" role="status">Opening file…</div>
      <template v-if="session">
        <div ref="body" class="pl-body">
          <div v-if="session.file.status" class="bad-text" role="alert">{{ session.file.message }}</div>
          <div class="pl-line"><span class="mono grow">{{ session.filename }}</span><button v-if="store.backup || (store.existing && draft)" class="key sm" :disabled="store.busy" @click="store.backup ? cancelCopy() : store.copy()">{{ store.backup ? 'Cancel copy' : 'Save a copy' }}</button></div>
          <details class="t2"><summary>Check import settings</summary>Check that Navidrome can read this folder and that no ignore rule excludes it. Enable AutoImportPlaylists and include the folder in PlaylistsPath. For an existing playlist, turn on Auto-import in Navidrome.</details>
          <template v-if="source || !draft">
            <div class="pl-line"><strong ref="previewTitle" tabindex="-1" class="grow">{{ store.dirty ? 'Proposed file' : 'Original file' }}</strong><button v-if="session.file.original_base64 !== undefined || store.editable" ref="exportButton" class="key" :disabled="store.previewing || (store.dirty && !store.text)" @click="store.exportFile">Export</button></div>
            <p v-if="store.previewing" class="t2">Preparing preview…</p>
            <pre v-else-if="store.text">{{ store.text }}</pre>
            <p v-else-if="store.editable && !store.problem">Complete the rules to preview this file.</p>
          </template>
          <div v-else-if="!store.page" class="t2" role="status">{{ store.listError || 'Loading rule fields…' }} <button v-if="store.listError" class="key" @click="refresh">Retry</button></div>
          <fieldset v-else :disabled="store.busy" class="pl-form">
            <div v-if="!store.existing" class="pl-meta">
              <h3>First import</h3>
              <label>Name <PlaylistText :model-value="draft.name" :placeholder="filename" @update:model-value="store.rename" /></label>
              <label>Filename <input id="pl-filename" v-model="session.filename" :aria-invalid="!!fieldErr('filename')" @input="session.suggested = false" /><span v-if="fieldErr('filename')" class="bad-text">{{ fieldErr('filename') }}</span></label>
              <label>Comment <PlaylistText v-model="draft.comment" /></label>
              <label>Visibility <select id="pl-public" v-model="draft.public" :aria-invalid="!!fieldErr('public')"><option :value="false">Private</option><option :value="true">Public</option></select><span v-if="fieldErr('public')" class="bad-text">{{ fieldErr('public') }}</span></label>
              <p v-if="store.backup || session.original" class="t2">Original visibility: {{ session.visibility }}. Check the visibility before saving.</p>
            </div>
            <div v-else class="t2">
              <p>File values · {{ draft.name || filename }} · {{ draft.public === undefined ? 'Visibility unspecified' : draft.public ? 'Public' : 'Private' }}</p>
              <p v-if="draft.comment">{{ draft.comment }}</p><p>Change the live name, comment, owner and visibility in Navidrome.</p>
            </div>
            <p class="t2">All Shelf accounts can access these files, including private playlists.</p>
            <p v-if="stats.personal" class="t2">Ratings, Loved and play history belong to the playlist owner. Navidrome uses the first admin for new imports.</p>
            <div class="sec-h"><h3>Match tracks</h3><span class="t2">{{ stats.count }} / 200 rules</span></div>
            <nav v-if="group && trail.length > 1" class="pl-line" aria-label="Group path"><button v-for="part of trail.slice(0, -1)" :key="part.node.id" class="link" @click="enter(part.node.id)">Group {{ part.path }}</button><span aria-current="location">Group {{ group.path }}</span></nav>
            <PlaylistGroup v-if="group" :node="group.node" :depth="trail.length" :level="0" :path="group.path" />
            <datalist id="playlist-genres" v-memo="[library.genres]"><option v-for="g of library.genres" :key="g.name" :value="g.name" /></datalist>
            <fieldset class="pl-sort" :disabled="!store.editable">
              <label>Sort by <select id="pl-sort" :aria-invalid="!!fieldErr('sort')" :value="draft.sort ?? ''" @change="setOpt('sort', $event)"><option value="">None</option><option v-for="key of store.page?.sorts" :key="key" :value="key">{{ labels[key] }}</option></select><span v-if="fieldErr('sort')" class="bad-text">{{ fieldErr('sort') }}</span></label>
              <label>Order <select id="pl-order" :aria-invalid="!!fieldErr('order')" :disabled="!canOrder" :value="draft.order ?? ''" @change="setOpt('order', $event)"><option value="">Default</option><option value="asc">Ascending</option><option value="desc">Descending</option></select><span v-if="fieldErr('order')" class="bad-text">{{ fieldErr('order') }}</span></label>
              <label>Track limit <input id="pl-limit" inputmode="numeric" :aria-invalid="!!fieldErr('limit')" :value="draft.limit" placeholder="No limit" @input="changeLimit" /><span v-if="fieldErr('limit')" class="bad-text">{{ fieldErr('limit') }}</span></label>
            </fieldset>
          </fieldset>
          <p v-if="store.existing && store.dirty" class="t2">Saving rewrites the JSON formatting. Review the .nsp file before saving.</p>
        </div>
        <div class="pl-bar">
          <div class="grow" role="status">
            <span v-if="status" :class="{ 'bad-text': status.bad }">{{ status.text }}</span>
            <div v-if="store.notice?.scan" :class="{ 'pl-warning': store.retry }">
              <div class="ell" :title="store.notice.file">{{ store.notice.file }}</div>{{ store.notice.text }}
              <button v-if="store.retry && (store.dirty || session.conflict)" class="link" :disabled="store.busy" @click="store.retryScan">Retry scan</button>
            </div>
            {{ store.notice?.warning }}
          </div>
          <template v-if="session.conflict"><button v-if="session.conflict !== 'missing'" class="key" @click="reload">Reload</button><button class="key" @click="showExport">Export options</button></template>
          <button v-else-if="store.retry && !store.dirty" class="key" :disabled="store.busy" @click="store.retryScan">Retry scan</button>
          <template v-else-if="store.editable"><button class="key" :disabled="!store.modified || store.busy" @click="store.revert">Revert</button><button class="key sun" :disabled="!canSave" @click="save()">Save</button></template>
        </div>
      </template>
    </section>
    <Modal v-if="prompt" :key="prompt.title" role="alertdialog" :title="prompt.title" describedby="playlist-question" :closable="!store.busy && prompt.kind !== 'saved'" @close="!store.busy && answer(prompt.kind === 'saved')">
      <p id="playlist-question" class="ask-body">{{ prompt.message }}</p>
      <div class="ask-keys">
        <button v-if="prompt.kind !== 'saved'" class="key" :disabled="store.busy" @click="answer(false)">{{ prompt.cancel ?? 'Cancel' }}</button>
        <button class="key" :class="{ sun: prompt.kind === 'saved' }" :disabled="store.busy" @click="answer(true)">{{ prompt.action }}</button>
        <button v-if="prompt.kind === 'leave'" class="key sun" :disabled="!canSave" @click="save(true)">Save</button>
      </div>
    </Modal>
  </main>
</template>
