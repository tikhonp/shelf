<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { keyColumns, keyPageForRoute, useKeys } from '../lib/keys'
import { useDownloads } from '../stores/downloads'
import { useHelp } from '../stores/help'
import { useInbox } from '../stores/inbox'
import LibGuide from './LibGuide.vue'
import Modal from './Modal.vue'

const help = useHelp(), route = useRoute(), inbox = useInbox(), downloads = useDownloads()
const bodyEl = ref<HTMLElement>()
const cols = computed(() => keyColumns(keyPageForRoute(route.name), { inbox: !!inbox.enabled, downloads: !!downloads.enabled }))

const onlyHelpModal = () => {
  if (!help.sheet) return false
  const modals = document.querySelectorAll('[aria-modal="true"], dialog[open]')
  return modals.length === 1 && modals[0]?.getAttribute('aria-labelledby') === 'dk-t' && !modals[0].closest('[inert]')
}

useKeys(
  [
    { key: '?', run: (e) => { if (!e.repeat) help.sheet = help.sheet === 'keys' ? null : 'keys' } },
    { key: 'g', run: (e) => { if (!e.repeat) help.sheet = help.sheet === 'guide' ? null : 'guide' } },
  ],
  { allowModal: true, enabled: onlyHelpModal },
)

watch(() => help.sheet, () => {
  if (bodyEl.value) bodyEl.value.scrollTop = 0
})
</script>

<template>
  <Modal v-if="help.sheet" title="Help" title-id="dk-t" max-width="960px" @close="help.sheet = null">
    <div class="help-seg">
      <div class="segk" role="radiogroup" aria-label="Help section">
        <button type="button" role="radio" :aria-checked="help.sheet === 'guide'" @click="help.sheet = 'guide'">Tagging guide</button>
        <button type="button" role="radio" :aria-checked="help.sheet === 'keys'" @click="help.sheet = 'keys'">Keyboard</button>
      </div>
    </div>
    <div ref="bodyEl" class="help-body">
      <LibGuide v-if="help.sheet === 'guide'" />
      <div v-else class="help-keys">
        <div v-for="(col, n) in cols" :key="n" class="col">
          <template v-for="g in col" :key="g.name">
            <h3 class="px t3">{{ g.name }}</h3>
            <div v-for="k in g.keys" :key="k.what" class="kc-row">
              <span>{{ k.what }}</span>
              <span class="kc-keys">
                <template v-for="(combo, ci) in k.combos" :key="ci">
                  <span v-if="ci" class="kc-or t3">/</span>
                  <kbd v-for="c in combo" :key="c" class="kc">{{ c }}</kbd>
                </template>
              </span>
            </div>
          </template>
        </div>
      </div>
    </div>
  </Modal>
</template>

<style scoped>
.rs .help-seg { padding: 12px 18px 0; }
.rs .help-body { max-height: calc(100dvh - 190px); overflow-y: auto; scrollbar-width: thin; }
.rs .help-keys { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(270px, 100%), 1fr)); gap: 8px 28px; padding: 6px 18px 20px; }
.rs .help-keys h3 { padding: 10px 0 6px; font-size: 12px; }
.rs .kc-or { display: inline-flex; align-items: center; padding: 0 2px; font-size: 12px; }
</style>
