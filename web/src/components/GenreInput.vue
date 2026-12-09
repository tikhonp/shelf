<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, useId, watch } from 'vue'
import { vVars } from '../lib/async'
import { count } from '../lib/format'
import { checkGenreValue, partAtCaret, suggestGenres, type GenrePart } from '../lib/genres'
import { useLibrary } from '../stores/library'

const props = defineProps<{
  id?: string
  modelValue: string
  inputClass?: string | Record<string, boolean> | (string | Record<string, boolean>)[]
  placeholder?: string
  readonly?: boolean
  disabled?: boolean
  ariaLabel?: string
  exclude?: string[]
}>()
const emit = defineEmits<{ 'update:modelValue': [string] }>()

const library = useLibrary()
const root = ref<HTMLElement>(), inputEl = ref<HTMLInputElement>(), popEl = ref<HTMLElement>()
const open = ref(false), active = ref(-1), up = ref(false), caret = ref(props.modelValue.length)
const teleportTo = ref<HTMLElement | null>(null), fixed = ref(false)
const popVars = ref<Record<string, string>>({})
const listId = useId()

onMounted(() => {
  teleportTo.value = root.value?.closest<HTMLElement>('.rs') ?? null
  void library.ensureGenres()
})

const editable = computed(() => !props.readonly && !props.disabled)
const activeSlice = computed(() => partAtCaret(props.modelValue, caret.value, library.genreSeparators))
const matches = computed(() => {
  if (!editable.value || !library.genresReady) return []
  const excluded = [...(props.exclude ?? []), ...activeSlice.value.others]
  return suggestGenres(activeSlice.value.part.text, library.genres, excluded)
})
const hasSuggestions = computed(() => matches.value.length > 0 && !(matches.value.length === 1 && matches.value[0]!.name === activeSlice.value.part.text))
const showList = computed(() => open.value && hasSuggestions.value)
let suppressFocusOpen = false
let pendingCaret: { value: string; caret: number } | null = null
const valueCheck = computed(() => (editable.value && library.genresReady ? checkGenreValue(props.modelValue, library.genres, library.genreSeparators) : { multi: false, issues: [] }))
const issues = computed(() => valueCheck.value.issues)
const optId = (i: number) => `${listId}-o-${i}`
const activeId = computed(() => (showList.value && active.value >= 0 && active.value < matches.value.length ? optId(active.value) : undefined))

function syncCaret() {
  caret.value = inputEl.value?.selectionStart ?? props.modelValue.length
}
function place(): boolean {
  const el = inputEl.value
  const r = el?.getBoundingClientRect()
  if (!el || !r || !r.height || !r.width) {
    up.value = false
    fixed.value = false
    return true
  }
  const scroller = el.closest<HTMLElement>('.vscroll, .lib-list, .rows')
  const sb = scroller?.getBoundingClientRect()
  const topBound = Math.max(8, sb && sb.height ? sb.top : 8)
  const bottomBound = Math.min(window.innerHeight - 8, sb && sb.height ? sb.bottom : window.innerHeight - 8)
  if (r.bottom < topBound || r.top > bottomBound) return false
  const below = bottomBound - r.bottom
  const above = r.top - topBound
  up.value = below < 220 && above > below
  if (teleportTo.value) {
    fixed.value = true
    const space = Math.max(80, Math.min(220, (up.value ? above : below) - 8))
    popVars.value = {
      '--gx': `${r.left}px`,
      '--gw': `${r.width}px`,
      '--gy': up.value ? 'auto' : `${r.bottom + 4}px`,
      '--gb': up.value ? `${window.innerHeight - r.top + 4}px` : 'auto',
      '--gmh': `${space}px`,
    }
  } else {
    fixed.value = false
  }
  return true
}
function onScrollOrResize(e: Event) {
  if (!showList.value) return
  if (e.type === 'scroll' && e.target instanceof Node && popEl.value?.contains(e.target)) return
  if (!place()) { open.value = false; active.value = -1 }
}
watch(showList, (shown) => {
  if (shown) {
    void nextTick(place)
    window.addEventListener('scroll', onScrollOrResize, true)
    window.addEventListener('resize', onScrollOrResize)
  } else {
    window.removeEventListener('scroll', onScrollOrResize, true)
    window.removeEventListener('resize', onScrollOrResize)
  }
})
watch(() => props.modelValue, (v) => {
  if (pendingCaret && pendingCaret.value === v) {
    caret.value = pendingCaret.caret
    pendingCaret = null
    return
  }
  pendingCaret = null
  if (!open.value) caret.value = v.length
})
onBeforeUnmount(() => {
  window.removeEventListener('scroll', onScrollOrResize, true)
  window.removeEventListener('resize', onScrollOrResize)
})

function scrollActive() {
  void nextTick(() => popEl.value?.querySelector<HTMLElement>('.hl')?.scrollIntoView?.({ block: 'nearest' }))
}
function replacePart(part: GenrePart, name: string) {
  const next = props.modelValue.slice(0, part.start) + name + props.modelValue.slice(part.end)
  const nextCaret = part.start + name.length
  pendingCaret = { value: next, caret: nextCaret }
  emit('update:modelValue', next)
  caret.value = nextCaret
  open.value = false
  active.value = -1
  void nextTick(() => {
    if (pendingCaret?.value === next) pendingCaret = null
    suppressFocusOpen = true
    inputEl.value?.focus()
    suppressFocusOpen = false
    if (props.modelValue === next) inputEl.value?.setSelectionRange?.(nextCaret, nextCaret)
  })
}
function pick(name: string) {
  replacePart(activeSlice.value.part, name)
}
function onFocus() {
  if (suppressFocusOpen) { suppressFocusOpen = false; return }
  if (!editable.value) return
  syncCaret()
  open.value = true
  active.value = -1
  place()
}
function onBlur() {
  open.value = false
  active.value = -1
}
function onInput(e: Event) {
  const el = e.target as HTMLInputElement
  caret.value = el.selectionStart ?? el.value.length
  emit('update:modelValue', el.value)
  if (!editable.value) return
  open.value = true
  active.value = -1
  place()
}
function onKey(e: KeyboardEvent) {
  if (!editable.value || e.isComposing || e.keyCode === 229) return
  if (e.key === 'ArrowDown') {
    if (!hasSuggestions.value) return
    e.preventDefault()
    if (!open.value) { open.value = true; active.value = 0; place() }
    else active.value = (active.value + 1) % matches.value.length
    scrollActive()
  } else if (e.key === 'ArrowUp' && showList.value) {
    e.preventDefault()
    active.value = active.value <= 0 ? matches.value.length - 1 : active.value - 1
    scrollActive()
  } else if (e.key === 'Enter' && showList.value) {
    if (active.value >= 0 && matches.value[active.value]) {
      e.preventDefault()
      pick(matches.value[active.value]!.name)
    } else {
      open.value = false
      active.value = -1
    }
  } else if (e.key === 'Escape' && showList.value) {
    e.preventDefault()
    e.stopPropagation()
    open.value = false
    active.value = -1
  } else if (e.key === 'Tab') {
    open.value = false
    active.value = -1
  }
}
</script>

<template>
  <div ref="root" class="genre-field">
    <div class="genre-row">
      <span class="lf-in grow">
        <input
          :id="id"
          ref="inputEl"
          :class="inputClass"
          :value="modelValue"
          :placeholder="placeholder"
          :readonly="readonly"
          :disabled="disabled"
          :aria-label="ariaLabel"
          autocomplete="off"
          role="combobox"
          aria-autocomplete="list"
          :aria-expanded="showList"
          :aria-controls="showList ? listId : undefined"
          :aria-activedescendant="activeId"
          @focus="onFocus"
          @blur="onBlur"
          @click="syncCaret"
          @keyup="syncCaret"
          @input="onInput"
          @keydown="onKey"
        />
        <slot name="inside" />
        <Teleport :to="teleportTo ?? 'body'" :disabled="!teleportTo">
          <div
            v-if="showList"
            :id="listId"
            ref="popEl"
            v-vars="fixed ? popVars : {}"
            class="pop genre-pop"
            :class="{ up, at: fixed }"
            role="listbox"
            aria-label="Library genres"
            @pointerdown.prevent
            @mousedown.prevent
          >
            <button
              v-for="(g, i) in matches"
              :id="optId(i)"
              :key="g.name"
              type="button"
              role="option"
              tabindex="-1"
              :aria-selected="i === active"
              :class="{ hl: i === active }"
              @click="pick(g.name)"
            >
              <span class="ell">{{ g.name }}</span>
              <span class="hint num" :title="count(g.albums, 'album')">{{ g.albums.toLocaleString('en-US') }}</span>
            </button>
          </div>
        </Teleport>
      </span>
      <slot name="after" />
    </div>
    <p v-for="issue in issues" :key="`${issue.part.start}:${issue.part.text}`" class="lf-note genre-hint" :class="`genre-${issue.status}`" role="status">
      <span class="led" :class="issue.status === 'new' ? '' : 'warn'" aria-hidden="true"></span>
      <span v-if="issue.status === 'new'">
        <template v-if="valueCheck.multi">"{{ issue.part.text }}" is a new genre, not in library yet.</template>
        <template v-else>New genre, not in library yet.</template>
      </span>
      <span v-else-if="issue.status === 'case'">
        <template v-if="valueCheck.multi">"{{ issue.part.text }}" is not in library. Library uses </template>
        <template v-else>Not in library. Library uses </template>
        <template v-for="(g, i) in issue.similar" :key="g.name"><template v-if="i">, </template><button type="button" class="link" @mousedown.prevent @click="replacePart(issue.part, g.name)">{{ g.name }}</button> ({{ count(g.albums, 'album') }})</template>.
      </span>
      <span v-else>
        <template v-if="valueCheck.multi">"{{ issue.part.text }}" is not in library. Possible typo? Library has </template>
        <template v-else>Not in library. Possible typo? Library has </template>
        <template v-for="(g, i) in issue.similar" :key="g.name"><template v-if="i">, </template><button type="button" class="link" @mousedown.prevent @click="replacePart(issue.part, g.name)">{{ g.name }}</button> ({{ count(g.albums, 'album') }})</template>.
      </span>
    </p>
  </div>
</template>

<style scoped>
.rs .genre-field { display: flex; flex-direction: column; gap: 4px; min-width: 0; }
.rs .genre-row { display: flex; align-items: center; gap: 8px; min-width: 0; }
.rs .genre-hint { flex-wrap: nowrap; }
</style>
