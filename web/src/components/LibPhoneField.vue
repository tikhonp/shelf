<script setup lang="ts">
import { computed } from 'vue'
import { useRouter } from 'vue-router'
import { fieldNote } from '../lib/notes'
import { fieldView, isLong, mainFields, offersFor, wasText } from '../lib/tags'
import { useEditor } from '../stores/editor'
import { useHelp } from '../stores/help'
import Icon from './Icon.vue'
import LibSugs from './LibSugs.vue'

const props = defineProps<{ field: string }>()
const editor = useEditor(), help = useHelp(), router = useRouter()
const note = computed(() => fieldNote(props.field))
const f = computed(() => mainFields.find((m) => m.field === props.field) ?? { field: props.field, label: props.field })
const view = computed(() => fieldView(editor.scope, props.field, editor.stage))
const rows = computed(() => (view.value.mixed ? [''] : view.value.values.length ? view.value.values : ['']))
const multi = computed(() => 'multi' in f.value && !!f.value.multi)
const readOnly = computed(() => view.value.readOnly)
const offers = computed(() => offersFor(editor.suggestions, props.field, editor.trackId, false, view.value, multi.value))
const notes = computed(() => (editor.suggestions?.notes ?? []).filter((n) => n.field === props.field && (!n.track || n.track === editor.trackId)))
const choices = computed(() => ('choices' in f.value ? f.value.choices : undefined))
const list = computed(() => (choices.value ? `pf-${props.field}-choices` : undefined))
const scopeWords = computed(() => (editor.selected ? `TRACK ${String(editor.selected.track).padStart(2, '0')} ONLY` : `ALL ${editor.readable.length} TRACKS`))
const was = computed(() => wasText(view.value.was))

function type(i: number, e: Event) {
  const v = (e.target as HTMLInputElement | HTMLTextAreaElement).value
  if (view.value.mixed || !multi.value) return editor.edit(props.field, v === '' ? [] : [v])
  const next = [...view.value.values]; next[i] = v; editor.edit(props.field, next)
}
const removeAt = (i: number) => editor.edit(props.field, view.value.values.filter((_, n) => n !== i))
</script>

<template>
  <section class="win" aria-labelledby="lf-t">
    <div class="tb">
      <button type="button" class="wbtn" aria-label="Back to the album" @click="router.push({ query: {} })"><Icon name="back" /></button>
      <h1 id="lf-t">{{ f.label }}</h1>
      <span class="stripes"></span>
      <button v-if="note" type="button" class="wbtn q" aria-label="Note on this page" :aria-pressed="!!help.note" @click="help.note = help.note ? null : { title: f.label, text: note }">?</button>
    </div>
    <div v-if="editor.album" class="vscroll pf-body">
      <div class="scope"><div class="lcd lib-scope"><span class="lcd-l ell">{{ scopeWords }}</span></div></div>
      <div class="col g8 pad">
        <label v-if="isLong(view.values)" class="lbl-f">{{ f.label }}<textarea class="lib-ta" :value="view.values[0] ?? ''" :readonly="readOnly" @input="type(0, $event)"></textarea></label>
        <div v-for="(v, i) in rows" v-else :key="i" class="line g8">
          <label class="lbl-f grow">{{ rows.length > 1 ? `${f.label} ${i + 1}` : f.label }}<input class="input" :value="v" :placeholder="view.mixed ? 'Mixed' : 'Empty'" :list="list" :readonly="readOnly" @input="type(i, $event)" /></label>
          <button v-if="multi && !readOnly && rows.length > 1" type="button" class="key sm icon rm" :aria-label="`Remove ${f.label} value ${i + 1}`" @click="removeAt(i)"><Icon name="close" /></button>
        </div>
        <datalist v-if="list" :id="list"><option v-for="c in choices" :key="c" :value="c" /></datalist>
        <span v-if="was" class="lf-was">{{ was }}</span>
        <p v-if="readOnly" class="lf-note"><Icon name="note" /><span>Shelf can't change this tag in this file.</span></p>
        <p v-if="editor.refusedOn(field)" class="lf-note refused" role="alert"><span class="led bad" aria-hidden="true"></span><span>Not saved: {{ editor.refusedOn(field) }}</span></p>
        <p v-for="n in notes" :key="n.message" class="lf-note"><Icon name="note" /><span>{{ n.message }}</span></p>
        <span v-if="!readOnly" class="lf-adds">
          <button v-if="multi && !view.mixed" type="button" class="lf-add" @click="editor.edit(field, [...view.values, ''])"><Icon name="plus" size="s" />Add value</button>
          <button v-if="view.staged" type="button" class="lf-add" @click="editor.drop(field)"><Icon name="revert" size="s" />Revert</button>
        </span>
      </div>
      <div class="col g8 pad"><LibSugs :offers="offers" :label="f.label" block @use="editor.take($event, multi)" /></div>
    </div>
  </section>
</template>

<style scoped>
.rs .pf-body { gap: 14px; padding: 14px 0 12px; }
.rs .pad, .rs .scope { padding: 0 12px; }
.rs .scope .lib-scope { position: relative; top: 0; margin: 0; }
.rs .rm { align-self: flex-end; margin-bottom: 5px; }
</style>
