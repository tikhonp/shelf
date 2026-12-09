<script setup lang="ts">
import { computed } from 'vue'
import { fieldNote } from '../lib/notes'
import { fieldView, foldOffers, isLong as tooLong, offersFor, pastedRelease, suggestionsFor, wasText, type MainField, type TagRow } from '../lib/tags'
import { useEditor } from '../stores/editor'
import GenreInput from './GenreInput.vue'
import Icon from './Icon.vue'
import LibSugs from './LibSugs.vue'
import LibTip from './LibTip.vue'

const props = defineProps<{ f?: MainField; row?: TagRow }>()
defineEmits<{ long: [] }>()
const editor = useEditor()

const target = computed(() => props.f?.field ?? props.row!.target)
const label = computed(() => props.f?.label ?? props.row!.key)
const multi = computed(() => !!(props.f?.multi ?? props.row?.multi))
const isGenre = computed(() => props.f?.field === 'genre' || props.row?.target === 'genre' || !!props.row?.fields.includes('genre') || props.row?.key.toUpperCase() === 'GENRE')
const view = computed(() => fieldView(editor.scope, target.value, editor.stage))
const locked = computed(() => !!(props.f?.perTrack ?? props.row?.perTrack) && !editor.selected)
const readOnly = computed(() => locked.value || view.value.readOnly)
const id = computed(() => `${props.row ? 'tag' : 'lf'}-${props.row?.key ?? props.f!.field}`)
const list = computed(() => (props.f?.choices ? `${id.value}-choices` : undefined))
const placeholder = computed(() => (view.value.mixed ? 'Mixed' : 'Empty'))
const rows = computed(() => (view.value.mixed ? [''] : view.value.values.length ? view.value.values : ['']))
const gone = computed(() => !!props.row && view.value.staged && view.value.values.length === 0 && !view.value.mixed)
const isLong = computed(() => (props.row?.key.startsWith('LYRICS') ?? false) || tooLong(view.value.values))
const was = computed(() => (gone.value ? '' : wasText(view.value.was)))
const offers = computed(() =>
  props.row
    ? foldOffers(props.row.fields.flatMap((f) => suggestionsFor(editor.suggestions, f, editor.trackId)), locked.value, view.value, multi.value)
    : offersFor(editor.suggestions, target.value, editor.trackId, locked.value, view.value, multi.value),
)
const notes = computed(() => (props.f ? (editor.suggestions?.notes ?? []).filter((n) => n.field === target.value && (!n.track || n.track === editor.trackId)) : []))
const on = computed(() => view.value.values[0] === '1')

function setAt(i: number, v: string) {
  const release = props.row?.fields.includes('musicbrainz_albumid') ? pastedRelease(v) : null
  if (release) void editor.loadSuggestions(release)
  if (view.value.mixed || !multi.value) return editor.edit(target.value, v === '' ? [] : [v])
  const next = [...view.value.values]; next[i] = v; editor.edit(target.value, next)
}
const typeAt = (i: number, e: Event) => setAt(i, (e.target as HTMLInputElement).value)
const otherValues = (i: number) => (multi.value ? rows.value.filter((_, n) => n !== i) : [])
const removeAt = (i: number) => editor.edit(target.value, view.value.values.filter((_, n) => n !== i))
</script>

<template>
  <div class="lf" :class="{ tagrow: !!row, cursor: editor.cursor === target }" :data-target="target" @focusin="editor.cursor = target">
    <label class="lf-l" :class="{ tag: !!row }" :for="id">
      <span v-if="view.staged" class="led stg" role="img" aria-label="Staged"></span>
      <LibTip v-if="f" :title="f.label" :note="fieldNote(f.field)" :open="editor.noteOn === target">{{ f.label }}</LibTip>
      <span v-else>{{ label }}</span>
    </label>
    <div class="lf-c">
      <div v-if="f?.flag" class="lf-flag">
        <button :id="id" type="button" class="rocker flat" :class="{ mixed: view.mixed }" role="switch" :aria-checked="on" :disabled="readOnly" @click="editor.edit(target, on ? [] : ['1'])">
          <span class="rk" aria-hidden="true"><span class="rk-case"><span class="rk-paddle"></span></span></span><span class="t2">{{ view.mixed ? 'Mixed' : on ? 'On' : 'Off' }}</span>
        </button>
      </div>
      <span v-else-if="gone" class="lf-in">
        <input :id="id" class="lib-in stg struck" :value="view.was?.values.join(', ') ?? ''" readonly />
        <button type="button" class="lf-rev" :aria-label="`Revert ${label}`" title="Revert" @click="editor.drop(target)"><Icon name="revert" /></button>
      </span>
      <span v-else-if="isLong" class="lf-in">
        <button :id="id" type="button" class="lib-in long" :class="{ stg: view.staged, ro: readOnly }" :disabled="locked" @click="$emit('long')"><span class="ell">{{ view.mixed ? 'Mixed' : view.values[0] || 'Empty' }}</span></button>
      </span>
      <template v-else>
        <template v-for="(v, i) in (multi ? rows : [view.values[0] ?? ''])" :key="i">
          <GenreInput
            v-if="isGenre"
            :id="i === 0 ? id : undefined"
            :model-value="v"
            :input-class="['lib-in', { mixed: view.mixed && !readOnly, stg: view.staged, ro: readOnly }]"
            :placeholder="placeholder"
            :readonly="readOnly"
            :aria-label="multi ? `${label}, value ${i + 1}` : undefined"
            :exclude="otherValues(i)"
            @update:model-value="setAt(i, $event)"
          >
            <template #inside>
              <span v-if="readOnly" class="lf-lock" aria-hidden="true"><Icon name="lock" /></span>
              <button v-else-if="multi && rows.length > 1" type="button" class="lf-rev" :aria-label="`Remove ${label} value ${i + 1}`" title="Remove" @click="removeAt(i)"><Icon name="close" /></button>
              <button v-else-if="view.staged" type="button" class="lf-rev" :aria-label="`Revert ${label}`" title="Revert" @click="editor.drop(target)"><Icon name="revert" /></button>
              <button v-else-if="row?.group === 'extended' && view.values.length > 0" type="button" class="lf-rev" :aria-label="`Delete ${label}`" title="Delete" @click="editor.edit(target, [])"><Icon name="close" /></button>
            </template>
          </GenreInput>
          <span v-else class="lf-in">
            <input :id="i === 0 ? id : undefined" class="lib-in" :class="{ mixed: view.mixed && !readOnly, stg: view.staged, ro: readOnly }" :value="v" :placeholder="placeholder" :list="list" :readonly="readOnly" :aria-label="multi ? `${label}, value ${i + 1}` : undefined" @input="typeAt(i, $event)" />
            <span v-if="readOnly" class="lf-lock" aria-hidden="true"><Icon name="lock" /></span>
            <button v-else-if="multi && rows.length > 1" type="button" class="lf-rev" :aria-label="`Remove ${label} value ${i + 1}`" title="Remove" @click="removeAt(i)"><Icon name="close" /></button>
            <button v-else-if="view.staged" type="button" class="lf-rev" :aria-label="`Revert ${label}`" title="Revert" @click="editor.drop(target)"><Icon name="revert" /></button>
            <button v-else-if="row?.group === 'extended' && view.values.length > 0" type="button" class="lf-rev" :aria-label="`Delete ${label}`" title="Delete" @click="editor.edit(target, [])"><Icon name="close" /></button>
          </span>
        </template>
        <datalist v-if="list" :id="list"><option v-for="c in f!.choices" :key="c" :value="c" /></datalist>
        <span v-if="multi && !readOnly && (!view.mixed || (view.staged && rows.length > 1))" class="lf-adds">
          <button v-if="!view.mixed" type="button" class="lf-add" @click="editor.edit(target, [...view.values, ''])"><Icon name="plus" size="s" />Add value</button>
          <button v-if="view.staged && rows.length > 1" type="button" class="lf-add" @click="editor.drop(target)"><Icon name="revert" size="s" />Revert</button>
        </span>
      </template>
      <span v-if="was" class="lf-was">{{ was }}</span>
      <p v-if="view.readOnly" class="lf-note"><Icon name="note" /><span>Shelf can't change this tag in this file.</span></p>
      <p v-if="editor.refusedOn(target)" class="lf-note refused" role="alert"><span class="led bad" aria-hidden="true"></span><span>Not saved: {{ editor.refusedOn(target) }}</span></p>
      <p v-for="n in notes" :key="n.message" class="lf-note"><Icon name="note" /><span>{{ n.message }}</span></p>
    </div>
    <div v-if="f || offers.shown.length + offers.rivals.length > 0" class="lf-s"><LibSugs :offers="offers" :label="label" @use="editor.take($event, multi)" /></div>
  </div>
</template>

<style scoped>
.rs .long { display: flex; align-items: center; text-align: left; cursor: pointer; }
.rs .long:disabled { cursor: default; }
</style>
