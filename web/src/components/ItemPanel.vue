<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { RouterLink, useRouter } from 'vue-router'
import { errorText, get } from '../api/client'
import type { Item, Ref, Track } from '../api/types'
import { releaseCounts } from '../lib/artist'
import { stateText, usePhone } from '../lib/async'
import { count, duration, kindWord, releaseDate } from '../lib/format'
import { menuFormats } from '../lib/formats'
import { sameQuality, tapes, words } from '../lib/quality'
import { useDownloads } from '../stores/downloads'
import { useSources } from '../stores/sources'
import Cover from './Cover.vue'
import FormatKnob from './FormatKnob.vue'
import Icon from './Icon.vue'
import ItemAction from './ItemAction.vue'
import ReleaseActions from './ReleaseActions.vue'

const props = defineProps<{ itemRef?: Ref; inlineItem?: Item }>()
const emit = defineEmits<{ close: []; open: [Item]; artist: [string] }>()
const phone = usePhone(), router = useRouter(), sources = useSources(), downloads = useDownloads()
const loaded = ref<Item | null>(null), error = ref(''), asking = ref(false), chosenFmt = ref(''), queuedNote = ref('')
const item = computed(() => props.inlineItem ?? loaded.value), refOf = computed(() => props.itemRef ?? props.inlineItem?.ref)

async function load(r: Ref | undefined) {
  if (!r || props.inlineItem) return
  loaded.value = null; error.value = ''; asking.value = false; queuedNote.value = ''
  try { const found = await get<Item>(`/api/items/${r.source}/${r.kind}/${encodeURIComponent(r.id)}`); if (r === props.itemRef) loaded.value = found }
  catch (err) { if (r === props.itemRef) error.value = errorText(err) }
}
watch(() => props.itemRef, load, { immediate: true })
watch(asking, (on) => { if (on && item.value) { chosenFmt.value = sources.defaultOf(item.value.ref.source)?.id ?? ''; queuedNote.value = '' } })

const heading = computed(() => kindWord(refOf.value?.kind ?? 'album')), noun = computed(() => heading.value.toLowerCase())
const article = computed(() => (/^[aeiou]/.test(noun.value) ? 'an' : 'a'))
const isGroup = computed(() => refOf.value?.kind === 'artist' || refOf.value?.kind === 'label')
const sourceName = computed(() => sources.name(refOf.value?.source ?? '')), tapeList = computed(() => tapes(item.value?.quality))
const facts = computed(() => {
  const it = item.value; if (!it) return ''
  const ts = it.tracks ?? [], n = ts.length || it.track_count, un = ts.filter((t) => t.unavailable).length
  const tText = un > 0 ? `${ts.length - un} of ${count(ts.length, 'track')} available` : n ? count(n, 'track') : ''
  return [it.year ? String(it.year) : '', tText, duration(it.duration), props.inlineItem ? it.label : ''].filter(Boolean).join(' · ')
})
const sectionFacts = computed(() => (item.value?.sections ?? []).filter((s) => s.items.length).map((s) => `${s.items.length} ${s.title.toLowerCase()}`).join(' · '))
const meta = computed(() => item.value ? [['Label', item.value.label], ['Release date', releaseDate(item.value.release_date)], ['Genre', item.value.genre], ['UPC', item.value.upc], ['Quality', words(item.value.quality)]].filter((m): m is [string, string] => !!m[1]) : [])
const statusOf = (it: Item) => stateText(downloads.liveStatus(it.ref, it.status))
const findArtist = () => { if (props.inlineItem && item.value?.artist) emit('artist', item.value.artist); else void router.push({ path: '/search', query: { q: item.value?.artist, type: 'artist' } }) }
const trackRef = (t: Track): Ref => ({ source: item.value!.ref.source, kind: 'track', id: t.id })
const allFormats = computed(() => (item.value ? menuFormats(sources.formats(item.value.ref.source)) : []))
const allLabel = computed(() => allFormats.value.find((f) => f.id === chosenFmt.value)?.label ?? '')
const counts = computed(() => releaseCounts(item.value?.sections ?? [], (it) => downloads.liveStatus(it.ref, it.status)?.state === 'in_library'))
const after = computed(() => (downloads.queued.length ? `after the ${downloads.queued.length} already queued` : ''))
async function confirmAll() {
  const it = item.value; if (!it) return
  const n = counts.value.toDownload, before = after.value
  if (!(await downloads.queue(it.ref, { format: chosenFmt.value || undefined, title: it.title, cover: it.cover_url }))) return
  if (phone.value) { downloads.notice = { title: 'Queued', text: `${count(n, 'release')} by ${it.title}`, sub: [allLabel.value, before].filter(Boolean).join(' · '), cover: it.cover_url ?? '', round: true, lamp: '', to: '/downloads' }; asking.value = false }
  else { downloads.notice = null; queuedNote.value = `${count(n, 'download')} queued` }
}
</script>

<template>
  <div v-if="inlineItem && item" class="col g14">
    <p class="t2 sm line g8">The link points to {{ article }} {{ noun }} on <span class="src">{{ sourceName }}</span></p>
    <div class="link-body">
      <div class="art link-art"><Cover :url="item.cover_url" :size="phone ? 188 : 200" :round="isGroup" big /><span v-for="(t, i) in tapeList" :key="t.text" class="stk" :class="[t.cls, i === 0 ? 'one' : 'two-tape']">{{ t.text }}</span></div>
      <div class="col g14 info">
        <div class="two g4 words"><h2 class="name lg-name">{{ item.title }}</h2><button v-if="item.artist" type="button" class="link by" @click="findArtist">{{ item.artist }}</button><span class="sub num">{{ facts }}</span></div>
        <button v-if="isGroup" type="button" class="key sun block" @click="emit('open', item)">Open the {{ noun }}</button>
        <template v-else><ReleaseActions :item="item" /><button v-if="phone && item.tracks?.length" type="button" class="key block" @click="emit('open', item)">Show the tracks</button></template>
      </div>
    </div>
    <div v-if="!phone && item.tracks?.length" class="rows boxed" role="table" :aria-label="`Tracks of ${item.title}`">
      <div v-for="t in item.tracks" :key="t.id" class="row g-trk" role="row">
        <span role="cell" class="t3 num r sm">{{ t.position }}</span>
        <span role="cell" class="two"><span class="line g8 trk-name" :class="{ t3: t.unavailable }"><span class="ell">{{ t.title }}</span><span v-if="t.version" class="ver">{{ t.version }}</span><span v-if="t.explicit" class="e" title="Explicit">E</span></span><span v-if="item.ref.kind === 'playlist' && t.artist" class="sub ell">{{ t.artist }}</span></span>
        <span role="cell" class="t2 num r sm">{{ duration(t.duration) }}</span>
        <span role="cell"><span v-if="t.unavailable" class="st"><span class="led off"></span>Unavailable</span><span v-else-if="tapes(t.quality).length" class="stks"><span v-for="tp in tapes(t.quality)" :key="tp.text" class="stk" :class="tp.cls">{{ tp.text }}</span></span></span>
        <span role="cell"><ItemAction v-if="!t.unavailable" :item-ref="trackRef(t)" :title="t.title" :quality="t.quality" :status="t.status" :cover="item.cover_url" layout="track" /></span>
      </div>
    </div>
  </div>

  <template v-else>
    <section class="win panel-win">
      <div class="tb">
        <button v-if="phone" type="button" class="wbtn" aria-label="Back to results" @click="emit('close')"><Icon name="back" /></button>
        <component :is="phone ? 'h1' : 'h2'">{{ heading }}</component><span class="stripes"></span>
        <a v-if="item?.url" class="wbtn" :href="item.url" target="_blank" rel="noreferrer" :aria-label="`Open on ${sourceName}`"><Icon name="open" /></a>
        <button v-if="!phone" type="button" class="wbtn" :aria-label="`Close the ${noun}`" @click="emit('close')"><Icon name="close" /></button>
      </div>
      <div class="vscroll body">
        <div v-if="error" class="note"><span class="led bad"></span><p>{{ error }}</p></div>
        <div v-else-if="!item" class="col g12" aria-busy="true"><span class="sr">Loading</span><span class="sk wide"></span><span class="sk half"></span><span class="sk wide"></span></div>
        <template v-else>
          <div class="line g16 head" :class="{ top: !isGroup }">
            <div class="art"><Cover :url="item.cover_url" :size="isGroup ? (phone ? 96 : 112) : phone ? 124 : 150" :round="isGroup" :big="!isGroup" /><span v-if="tapeList[0]" class="stk tilt" :class="tapeList[0].cls">{{ tapeList[0].text }}</span></div>
            <div class="two g4 grow">
              <span class="src">{{ sourceName }} · {{ heading }}</span>
              <component :is="phone ? 'h2' : 'h3'" class="name line g8"><span class="ell">{{ item.title }}</span><span v-if="item.version" class="ver">{{ item.version }}</span><span v-if="item.explicit" class="e" title="Explicit">E</span></component>
              <button v-if="item.artist && !isGroup && item.ref.kind !== 'playlist'" type="button" class="link by" @click="findArtist">{{ item.artist }}</button>
              <span v-else-if="item.artist && !isGroup" class="by bold">{{ item.artist }}</span>
              <span class="sub num">{{ isGroup ? sectionFacts : facts }}</span>
              <span v-if="phone && item.label" class="sub">{{ item.label }}</span>
            </div>
          </div>
          <template v-if="isGroup">
            <button type="button" class="key sun lg block" :aria-expanded="asking" @click="asking = !asking"><Icon name="download" />Download all</button>
            <div v-if="asking && !phone && queuedNote" class="panel line g12" role="status"><span class="led"></span><div class="two grow"><span class="bold">{{ queuedNote }}</span><span class="sub">{{ [allLabel, after].filter(Boolean).join(' · ') }}</span></div><RouterLink class="key sm" to="/downloads">View</RouterLink><button type="button" class="key sm icon flat" aria-label="Dismiss" @click="asking = false"><Icon name="close" /></button></div>
            <div v-else-if="asking && !phone" class="panel col g14">
              <h4 class="ask">Download {{ count(counts.toDownload, 'release') }} by {{ item.title }}?</h4>
              <div class="line g14 wrap">
                <div class="lcd facts" role="img" :aria-label="`${counts.toDownload} to download, ${counts.inLibrary} in library are skipped`">
                  <div v-for="s in counts.sections" :key="s.title" class="lcd-l lcd-row"><span>{{ s.title.toUpperCase() }}</span><span class="num">{{ s.count }}</span></div>
                  <div class="lcd-l lcd-row"><span>IN LIBRARY, SKIPPED</span><span class="num">{{ counts.inLibrary }}</span></div>
                </div>
                <FormatKnob v-model="chosenFmt" :formats="allFormats" :size="56" />
              </div>
              <p class="t2 sm">Each release becomes its own download<template v-if="after">, {{ after }}</template>.</p>
              <div class="line g12"><button type="button" class="key grow" @click="asking = false">Cancel</button><button type="button" class="key sun main" :disabled="!counts.toDownload" @click="confirmAll">Download {{ counts.toDownload }} · {{ allLabel }}</button></div>
            </div>
            <section v-for="s in item.sections ?? []" :key="s.id" class="col">
              <template v-if="s.items.length">
                <div class="sec-h"><h4 class="px">{{ s.title }}</h4><span class="t3 sm num">{{ s.items.length }}</span></div>
                <div class="rows" role="table" :aria-label="s.title">
                  <div v-for="a in s.items" :key="a.ref.id" class="row g-alb release" role="row">
                    <span role="cell"><Cover :url="a.cover_url" :size="phone ? 52 : 46" /></span>
                    <span role="cell" class="two">
                      <button type="button" class="ttl ttl-btn" @click="emit('open', a)"><span class="ell">{{ a.title }}</span><span v-if="a.version" class="ver">{{ a.version }}</span><span v-if="a.explicit" class="e" title="Explicit">E</span></button>
                      <span class="sub ell">{{ [a.year, a.track_count ? count(a.track_count, 'track') : ''].filter(Boolean).join(' · ') }}</span>
                      <span v-if="phone" class="line g10 extra"><span v-if="tapes(a.quality).length" class="stks"><span v-for="t in tapes(a.quality)" :key="t.text" class="stk" :class="t.cls">{{ t.text }}</span></span><span v-if="statusOf(a)" class="st"><span class="led" :class="statusOf(a)!.led"></span>{{ statusOf(a)!.text }}</span></span>
                    </span>
                    <span v-if="!phone" role="cell"><span v-if="tapes(a.quality).length" class="stks"><span v-for="t in tapes(a.quality)" :key="t.text" class="stk" :class="t.cls">{{ t.text }}</span></span></span>
                    <span role="cell"><ItemAction :item-ref="a.ref" :title="a.title" :quality="a.quality" :status="a.status" :cover="a.cover_url" layout="narrow" /></span>
                  </div>
                </div>
              </template>
            </section>
          </template>
          <template v-else>
            <ReleaseActions :item="item" />
            <dl v-if="!phone && meta.length" class="meta panel"><template v-for="m in meta" :key="m[0]"><dt>{{ m[0] }}</dt><dd :class="{ mono: m[0] === 'UPC' }">{{ m[1] }}</dd></template></dl>
            <section v-if="item.tracks?.length" class="col">
              <div class="sec-h"><h3 class="px">Tracks</h3><span class="t3 sm num">{{ sameQuality(item.tracks) || item.tracks.length }}</span></div>
              <div class="rows" :class="{ boxed: !phone }" role="table" :aria-label="`Tracks of ${item.title}`">
                <div v-for="t in item.tracks" :key="t.id" class="row" :class="phone ? 'g-trk-ph' : 'g-trk'" role="row">
                  <span role="cell" class="t3 num r sm">{{ t.position }}</span>
                  <span role="cell" class="two">
                    <span class="line g8 trk-name" :class="{ t3: t.unavailable }"><span class="ell">{{ t.title }}</span><span v-if="t.version" class="ver">{{ t.version }}</span><span v-if="t.explicit" class="e" title="Explicit">E</span></span>
                    <span v-if="phone && t.unavailable" class="sub ell">{{ [item.ref.kind === 'playlist' ? t.artist : '', 'Unavailable'].filter(Boolean).join(' · ') }}</span>
                    <span v-else-if="item.ref.kind === 'playlist' && t.artist" class="sub ell">{{ t.artist }}</span>
                  </span>
                  <span role="cell" class="t2 num r sm">{{ duration(t.duration) }}</span>
                  <span v-if="!phone" role="cell"><span v-if="t.unavailable" class="st"><span class="led off"></span>Unavailable</span><span v-else-if="tapes(t.quality).length" class="stks"><span v-for="tp in tapes(t.quality)" :key="tp.text" class="stk" :class="tp.cls">{{ tp.text }}</span></span></span>
                  <span role="cell"><ItemAction v-if="!t.unavailable" :item-ref="trackRef(t)" :title="t.title" :quality="t.quality" :status="t.status" :cover="item.cover_url" :layout="phone ? 'narrow' : 'track'" /></span>
                </div>
              </div>
            </section>
          </template>
        </template>
      </div>
    </section>
    <section v-if="asking && phone && item" class="win slot" aria-label="Download all">
      <div class="tb slot-tb"><h2>Download all</h2><span class="stripes"></span><button type="button" class="wbtn" aria-label="Close" @click="asking = false"><Icon name="close" /></button></div>
      <div class="col g12 win-body">
        <p class="ask-line">{{ count(counts.toDownload, 'release') }} by {{ item.title }}.<template v-if="counts.inLibrary"> Shelf skips the {{ counts.inLibrary }} already in your library.</template></p>
        <div class="segk block" role="radiogroup" aria-label="Format"><button v-for="f in allFormats" :key="f.id" type="button" role="radio" :aria-checked="f.id === chosenFmt" @click="chosenFmt = f.id">{{ f.label }}</button></div>
        <div class="line g10"><button type="button" class="key grow" @click="asking = false">Cancel</button><button type="button" class="key sun main" :disabled="!counts.toDownload" @click="confirmAll">Download {{ counts.toDownload }}</button></div>
      </div>
    </section>
  </template>
</template>

<style scoped>
.rs .body { gap: 16px; padding: 14px; } .rs .head.top { align-items: flex-start; } .rs .art { position: relative; flex: none; }
.rs .tilt { position: absolute; right: -10px; bottom: 10px; height: 26px; transform: rotate(-6deg); }
.rs .name { font-size: 21px; font-weight: 700; line-height: 1.2; flex-wrap: wrap; } .rs .lg-name { font-size: 24px; } .rs .name .ell { white-space: normal; }
.rs .by { font-size: 15px; font-weight: 600; text-align: left; } .rs .wide { width: 80%; } .rs .half { width: 55%; }
.rs .extra { flex-wrap: wrap; row-gap: 4px; margin-top: 3px; } .rs .link-body { display: flex; flex-wrap: wrap; gap: 28px; align-items: flex-start; }
.rs .link-art { margin: 4px 12px 0 6px; } .rs .info { flex: 1 1 340px; }
.rs .stk.one { position: absolute; left: -14px; top: 14px; height: 26px; transform: rotate(-8deg); } .rs .stk.two-tape { position: absolute; right: -16px; bottom: 18px; height: 26px; transform: rotate(5deg); }
.rs .boxed { overflow: hidden; border: 1px solid var(--ink); border-radius: 6px; } .rs .trk-name { font-size: 15px; }
.rs .g-trk-ph { grid-template-columns: 24px minmax(0, 1fr) 44px 46px; min-height: 56px; padding: 4px 0 4px 2px; }
.rs .ask-line { font-size: 15px; line-height: 1.4; } .rs .ask { font-size: 17px; font-weight: 700; } .rs .main { flex: 2; } .rs .facts { flex: 1 1 190px; gap: 4px; }
@media (max-width: 719px) {
  .rs .body { padding: 12px; } .rs .tilt { right: -4px; bottom: 6px; } .rs .release { grid-template-columns: 52px minmax(0, 1fr) 46px; min-height: 72px; padding: 8px 2px; }
  .rs .link-body { flex-direction: column; align-items: stretch; gap: 14px; } .rs .link-art { align-self: center; margin: 8px 0 0; } .rs .info { flex: none; } .rs .words { align-items: center; text-align: center; }
}
@media (min-width: 720px) { .rs .panel-win .body { overflow: visible; } }
</style>
