<script lang="ts">
import { inject, type ComputedRef, type InjectionKey, type Ref } from 'vue'
import PlaylistText from './PlaylistText.vue'
import { usePhone } from '../lib/async'
import { labels, usePlaylists, type Group, type Rule } from '../stores/playlists'
export const groupCtxKey: InjectionKey<{ expanded: Ref<string>; full: ComputedRef<boolean>; enter(id: string): void; add(parent: Group, group: boolean): void; remove(parent: Group, index: number): void; toggle(id: string): void }> = Symbol()
</script>
<script setup lang="ts">
defineProps<{ node: Group; depth: number; level: number; path: string }>()
const store = usePlaylists(), phone = usePhone(), ctx = inject(groupCtxKey)!
const fieldOf = (r: Rule) => store.fieldMap[r.field], err = (id: string) => store.problem?.node_id === id ? store.problem.message : ''
const changeField = (r: Rule, e: Event) => { r.field = (e.target as HTMLSelectElement).value; const f = fieldOf(r)!; r.operator = f.operators[0]!; r.value = f.type === 'boolean' ? true : '' }
const sentence = (r: Rule) => { const v = typeof r.value === 'boolean' ? (r.value ? 'Yes' : 'No') : r.value === '' ? '…' : r.value; return [labels[r.field], labels[r.operator], v, fieldOf(r)?.type === 'days' ? (v === 1 ? 'day' : 'days') : ''].join(' ').trim() }
</script>
<template>
  <section :id="node.id" class="pl-group" :class="{ nested: level }" :aria-label="'Group ' + path" tabindex="-1">
    <div v-if="store.editable" class="pl-line"><div class="segk" role="group" :aria-label="'Match rules in group ' + path"><button v-for="k in (['all', 'any'] as const)" :key="k" :aria-pressed="node.group === k" @click="node.group = k">{{ k === 'all' ? 'All' : 'Any' }}</button></div>
      <button v-for="g in [false, true]" :key="String(g)" class="key sm" :aria-label="`Add ${g ? 'group' : 'rule'} to group ${path}`" :disabled="ctx.full.value || (g && depth >= 8)" @click="ctx.add(node, g)">+ {{ g ? 'Group' : 'Rule' }}</button></div>
    <strong v-else>{{ node.group === 'all' ? 'All' : 'Any' }}</strong>
    <p v-if="err(node.id)" class="bad-text">{{ err(node.id) }}</p>
    <template v-for="(child, i) of node.children" :key="child.id" v-memo="'group' in child ? [child, child.group, child.children.length, store.editable, phone, path, depth, level, i] : [child, child.field, child.operator, child.value, store.editable, phone, phone && ctx.expanded.value === child.id, err(child.id), path, i, store.page?.fields, store.fieldMap]">
      <div v-if="'group' in child" class="pl-child">
        <div class="pl-line between"><button class="link" :aria-label="`Open group ${path}.${i + 1}`" @click="ctx.enter(child.id)">Group {{ path }}.{{ i + 1 }} · {{ child.group === 'all' ? 'All' : 'Any' }} ({{ child.children.length }})</button><button v-if="store.editable" class="key sm" :aria-label="`Remove group ${path}.${i + 1}`" @click="ctx.remove(node, i)">Remove</button></div>
        <PlaylistGroup v-if="!phone && level < 2" :node="child" :depth="depth + 1" :level="level + 1" :path="`${path}.${i + 1}`" />
      </div>
      <p v-else-if="!store.editable">{{ sentence(child) }}</p>
      <div v-else :id="child.id" class="pl-rule" role="group" :aria-label="`Rule ${path}.${i + 1}`">
        <button v-if="phone" class="pl-sentence" :aria-expanded="ctx.expanded.value === child.id" @click="ctx.toggle(child.id)">{{ sentence(child) }}</button>
        <template v-if="!phone || ctx.expanded.value === child.id">
          <select :aria-label="`Field ${path}.${i + 1}`" :value="child.field" @change="changeField(child, $event)"><option v-for="f in store.page?.fields" :key="f.key" :value="f.key">{{ labels[f.key] }}</option></select>
          <select v-model="child.operator" :aria-label="`Comparison ${path}.${i + 1}`"><option v-for="op in fieldOf(child)?.operators" :key="op" :value="op">{{ labels[op] }}</option></select>
          <select v-if="fieldOf(child)?.type === 'boolean'" v-model="child.value" :aria-label="`Value ${path}.${i + 1}`"><option :value="true">Yes</option><option :value="false">No</option></select>
          <PlaylistText v-else-if="fieldOf(child)?.type === 'text'" v-model="child.value" :list="child.field === 'genre' ? 'playlist-genres' : undefined" :aria-label="`Value ${path}.${i + 1}`" :aria-invalid="!!err(child.id)" :placeholder="labels[child.field]" />
          <input v-else v-model.number="child.value" type="number" step="1" :min="fieldOf(child)?.type === 'days' ? 1 : child.field === 'year' ? undefined : 0" :max="child.field === 'rating' ? 5 : undefined" :placeholder="fieldOf(child)?.type === 'days' ? 'Days' : labels[child.field]" :aria-label="`${fieldOf(child)?.type === 'days' ? 'Days' : 'Value'} ${path}.${i + 1}`" :aria-invalid="!!err(child.id)" />
          <div class="pl-line"><button v-if="phone" class="key" @click="ctx.toggle('')">Done</button><button class="key sm" :aria-label="`Remove rule ${path}.${i + 1}`" @click="ctx.remove(node, i)">Remove</button></div>
        </template>
        <p v-if="err(child.id)" class="bad-text">{{ err(child.id) }}</p>
      </div>
    </template>
  </section>
</template>
