<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, useId, watch } from 'vue'
import { RouterLink } from 'vue-router'
import type { Connection } from '../api/agents'
import { copyText, useMinute, usePhone } from '../lib/async'
import { ago, plural, shortDay } from '../lib/format'
import { useAgents, type Created } from '../stores/agents'
import { useInbox } from '../stores/inbox'
import LibTip from './LibTip.vue'
import PartCard from './PartCard.vue'

const opWords: Record<string, { name: string; summary: string }> = {
  'library.read': { name: 'Read the library', summary: 'Albums, tags, local suggestions' },
  'library.lookup': { name: 'Look up', summary: 'MusicBrainz, sources, LRCLIB' },
  'history.read': { name: 'History', summary: 'Changes and who made them' },
  'covers.upload': { name: 'Upload covers', summary: 'Images for proposals' },
  'proposals.write': { name: 'Propose', summary: 'Create, revise, comment, withdraw' },
  'memory.write': { name: 'Memory', summary: 'Notes kept between runs' },
}
const agents = useAgents(), inbox = useInbox(), now = useMinute(), phone = usePhone(), nut = `jk-${useId()}`
const name = ref(''), ops = ref<string[]>([]), asking = ref<{ id: number; what: 'revoke' | 'renew' } | null>(null), choosing = ref(false)
const showRevoked = ref(false), justRevoked = ref<number[]>([])
const copied = ref(false), copyNote = ref(''), closing = ref(false), tokenEl = ref<HTMLElement[] | HTMLElement | null>(null), promptEl = ref<HTMLElement[] | HTMLElement | null>(null)
const allOps = () => agents.setup?.operations.map((o) => o.name) ?? []

onMounted(() => { if (inbox.enabled) void agents.load() })
onBeforeUnmount(() => agents.forget())
watch(() => inbox.enabled, (on) => { if (on) void agents.load() })
watch(() => agents.setup?.operations, (list) => { if (list && !ops.value.length) ops.value = allOps() }, { immediate: true })
watch(() => agents.created?.token, () => { copied.value = false; copyNote.value = ''; closing.value = false })

const active = computed(() => agents.connections.filter((c) => !c.revoked_at))
const revoked = computed(() => agents.connections.filter((c) => c.revoked_at))
const visibleRevoked = computed(() => (showRevoked.value ? revoked.value : revoked.value.filter((c) => justRevoked.value.includes(c.id))))
const hiddenRevokedCount = computed(() => revoked.value.length - visibleRevoked.value.length)
const units = computed(() => [...active.value, ...visibleRevoked.value])
const pending = computed(() => agents.connections.reduce((n, c) => n + (c.proposals ?? 0), 0))
const fresh = computed(() => (agents.created && !agents.created.renewed ? agents.created : null))
const renewed = (c: Connection) => (agents.created?.renewed && agents.created.connection.id === c.id ? agents.created : null)
const locked = computed(() => !!fresh.value), up = (s: string) => s.toUpperCase()
const allowed = computed(() => { const n = allOps().length; return ops.value.length === n ? 'Everything' : !ops.value.length ? 'Nothing' : `${ops.value.length} of ${n}` })
function facts(c: Connection): string[] {
  if (c.revoked_at) return [`REVOKED ${up(ago(c.revoked_at, now.value))}`, 'TOKEN REFUSED']
  const run = c.last_run_at ?? c.last_used_at, work = [plural(c.proposals ?? 0, 'proposal'), ...(c.rules ? [plural(c.rules, 'rule')] : [])].join(' · ')
  return [run ? `LAST RUN ${up(ago(run, now.value))}` : 'NOT USED YET', up(work)]
}
const note = (c: Connection) => c.revoked_at ? (c.revoked_by ? `Revoked by ${c.revoked_by}` : ({ account_deleted: 'Its creator was deleted', cli: 'Revoked from the CLI' }[c.revoke_reason] ?? 'Revoked'))
  : (phone.value ? `Added by ${c.created_by}` : `Added by ${c.created_by} on ${shortDay(c.created_at)}`)
const asks = (c: Connection, what: 'revoke' | 'renew') => asking.value?.id === c.id && asking.value.what === what
const jack = (c: Connection) => (c.revoked_at ? 'out' : asks(c, 'revoke') ? 'asking' : 'in')
const create = () => agents.create(name.value.trim(), ops.value)
const revoke = async (id: number) => {
  // Keep a newly revoked unit mounted so the plug-out transition and confirmation remain visible.
  if (!justRevoked.value.includes(id)) justRevoked.value = [...justRevoked.value, id]
  if (await agents.revoke(id)) asking.value = null
  else justRevoked.value = justRevoked.value.filter((x) => x !== id)
}
const toggleRevoked = () => {
  if (hiddenRevokedCount.value > 0) showRevoked.value = true
  else { showRevoked.value = false; justRevoked.value = [] }
}
const renew = async (id: number) => { if (await agents.renew(id)) asking.value = null }
const closeSecret = (resetForm: boolean) => { agents.forget(); if (resetForm) { name.value = ''; ops.value = allOps(); choosing.value = false } }
const toggleOp = (n: string) => { if (!locked.value) ops.value = ops.value.includes(n) ? ops.value.filter((x) => x !== n) : [...ops.value, n] }
async function copySecret(created: Created, what: 'token' | 'prompt') {
  const el = what === 'token' ? tokenEl.value : promptEl.value
  const ok = await copyText(what === 'token' ? created.token : created.prompt, Array.isArray(el) ? el[0] ?? null : el)
  copied.value = true; closing.value = false
  copyNote.value = ok ? (what === 'token' ? 'Secret copied.' : 'Prompt copied.') : 'Copy it from the selected text.'
}
const doneSecret = (resetForm: boolean) => { if (!copied.value) { closing.value = true; return }; closeSecret(resetForm) }
</script>

<template>
  <template v-if="inbox.enabled">
    <PartCard name="Agents" :lamp="active.length ? 'ok' : 'off'" note="A person accepts each change" :lines="[`${active.length} CONNECTED`, `${plural(pending, 'proposal')} pending`.toUpperCase()]">
      <div class="ag-gear">
        <RouterLink class="msgbtn" to="/inbox" :data-lit="pending > 0 ? '' : undefined" :aria-label="pending > 0 ? 'Open the Inbox, proposals wait' : 'Open the Inbox'"><span class="msg-cap" aria-hidden="true"><span class="msg-lens"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M3 13h5l1.5 3h5L16 13h5" /><path d="M5 5h14l2 8v6H3v-6z" /></svg></span></span><span class="gear-name" aria-hidden="true">{{ phone ? 'Inbox' : 'Open the Inbox' }}</span></RouterLink>
        <RouterLink class="key fdbtn" to="/inbox/memory"><span class="fd" aria-hidden="true"><span class="fd-disk"></span><span class="fd-face"></span></span>Memory</RouterLink>
        <button v-if="revoked.length" type="button" class="key ag-rev" :aria-expanded="!hiddenRevokedCount" @click="toggleRevoked">{{ hiddenRevokedCount ? `Show ${hiddenRevokedCount} revoked` : 'Hide revoked' }}</button>
      </div>
      <p v-if="agents.error" class="bad-text sm ag-full" role="alert">{{ agents.error }}</p>
    </PartCard>

    <PartCard v-for="c in units" :key="c.id" class="ag-c" :class="{ gone: c.revoked_at }" :name="c.name" :lamp="c.revoked_at ? 'off' : 'ok'" :note="note(c)" :lines="facts(c)">
      <div class="col g10 ag-side">
        <div v-if="!c.revoked_at" class="stks" aria-label="Allowed"><span v-for="op in c.operations" :key="op" class="stk">{{ opWords[op]?.name ?? op }}</span></div>
        <div class="line g10 wrap" :data-jack="jack(c)">
          <component :is="c.revoked_at ? 'span' : 'button'" :type="c.revoked_at ? undefined : 'button'" class="jackbtn" :class="{ idle: c.revoked_at }" :aria-hidden="c.revoked_at ? 'true' : undefined" :aria-label="c.revoked_at ? undefined : `Revoke ${c.name}`" :aria-expanded="c.revoked_at ? undefined : asks(c, 'revoke')" @click="!c.revoked_at && (asking = { id: c.id, what: 'revoke' })">
            <svg class="jack" width="78" height="44" viewBox="0 0 78 44" aria-hidden="true">
              <defs><radialGradient :id="`${nut}-${c.id}`" cx="38%" cy="30%" r="75%"><stop offset="0" stop-color="#F4F6F8" /><stop offset=".55" stop-color="#A3AAB4" /><stop offset="1" stop-color="#3F454E" /></radialGradient></defs>
              <circle cx="60" cy="22" r="15" :fill="`url(#${nut}-${c.id})`" stroke="#0A0C10" stroke-width="1.5" /><circle cx="60" cy="22" r="7" fill="#07090C" />
              <g class="plug"><path d="M14 22 C 4 22, 2 34, -8 44" fill="none" stroke="#0A0C10" stroke-width="7" stroke-linecap="round" opacity=".45" /><path d="M14 22 C 4 22, 2 34, -8 44" fill="none" stroke="#D9483B" stroke-width="5" stroke-linecap="round" /><rect x="14" y="15" width="22" height="14" rx="3" fill="#2A2F37" stroke="#0A0C10" /><path d="M19 16v12M23 16v12M27 16v12" stroke="rgba(255,255,255,.18)" stroke-width="1.5" /><rect x="36" y="18.5" width="16" height="7" rx="1" fill="#C9CED6" stroke="#0A0C10" /><rect x="52" y="19.5" width="8" height="5" rx="2.5" fill="#E2B84B" stroke="#0A0C10" /></g>
            </svg>
            <span v-if="!c.revoked_at" class="gear-name" aria-hidden="true">Revoke</span>
          </component>
          <span v-if="c.revoked_at" class="sub">Unplugged. Its proposals stay in the Inbox.</span>
          <template v-else-if="asks(c, 'revoke')"><span class="sub">Revoke {{ c.name }}? Its token stops working at once.</span><button type="button" class="key sm" @click="asking = null">Cancel</button><button type="button" class="key sm sun" :disabled="agents.busy" @click="revoke(c.id)">Revoke</button></template>
          <template v-else-if="asks(c, 'renew')"><span class="sub">Give {{ c.name }} a new secret? The old one stops working at once.</span><button type="button" class="key sm" @click="asking = null">Cancel</button><button type="button" class="key sm sun" :disabled="agents.busy" @click="renew(c.id)">New secret</button></template>
          <button v-else-if="agents.canCreate && !renewed(c)" type="button" class="key sm" @click="asking = { id: c.id, what: 'renew' }"><LibTip title="New secret" note="Shelf keeps only a hash of the secret, so it can't show the old one. A new secret keeps the connection's permissions, proposals and memory.">New secret</LibTip></button>
        </div>
        <div v-if="renewed(c)" class="note secret" role="region" aria-label="New secret prompt">
          <span class="bold">Prompt for {{ renewed(c)!.connection.name }}</span>
          <span class="sub">Shelf shows it once. The old secret no longer works. The prompt holds the connection's secret, so paste it only into the agent. The secret reaches tags, lyrics, file names, history and authors.</span>
          <pre ref="promptEl" class="mono prompt">{{ renewed(c)!.prompt }}</pre>
          <span class="sub">The secret alone, for SHELF_AGENT_TOKEN</span><code ref="tokenEl" class="mono tok">{{ renewed(c)!.token }}</code>
          <div class="line g10 wrap">
            <button type="button" class="key sm sun" @click="copySecret(renewed(c)!, 'prompt')">Copy prompt</button>
            <button type="button" class="key sm" @click="copySecret(renewed(c)!, 'token')">Copy secret</button>
            <span v-if="copyNote" class="sub" role="status">{{ copyNote }}</span><span class="grow"></span>
            <template v-if="closing"><span class="sub" role="alert">Nothing copied yet, and Shelf shows it only once.</span><button type="button" class="key sm" @click="closeSecret(false)">Close anyway</button></template>
            <button v-else type="button" class="key sm" @click="doneSecret(false)">Done</button>
          </div>
        </div>
      </div>
    </PartCard>

    <PartCard name="Connect" lamp="off" note="Shelf shows the prompt once" :lines="[]" class="ag-c">
      <form v-if="agents.canCreate" class="col g14 ag-form" aria-label="Connect an agent" @submit.prevent="create">
        <label class="lbl-f">Name<input v-model="name" class="input" maxlength="64" placeholder="Claude at home" autocomplete="off" required :readonly="locked" :aria-readonly="locked" /></label>
        <fieldset v-if="agents.setup?.operations.length" class="ops">
          <legend class="lbl-f">Allowed</legend>
          <div class="line g10"><span class="t2">{{ allowed }}</span><button type="button" class="key sm" :aria-expanded="choosing" aria-controls="ag-ops" @click="choosing = !choosing">{{ choosing ? 'Hide' : 'Choose' }}</button></div>
          <div v-if="choosing" id="ag-ops" class="lib-bank op-grid">
            <button v-for="o in agents.setup.operations" :key="o.name" type="button" class="rocker" role="switch" :aria-checked="ops.includes(o.name)" :aria-disabled="locked ? 'true' : undefined" @click="toggleOp(o.name)"><span class="rk" aria-hidden="true">ON<span class="rk-case"><span class="rk-paddle"></span></span>OFF</span><span class="rk-t"><span class="rk-name">{{ opWords[o.name]?.name ?? o.name }}</span><span class="rk-state">{{ opWords[o.name]?.summary ?? o.summary }}</span></span></button>
          </div>
        </fieldset>
        <div><button type="submit" class="key" :class="{ sun: !locked, block: phone }" :disabled="agents.busy || locked || !name.trim()"><LibTip title="Connect" note="Makes a connection with the permissions that are on. No agent can accept, save or delete, whatever it is allowed.">Connect</LibTip></button></div>
        <div v-if="fresh" class="note secret" role="region" aria-label="New connection prompt">
          <span class="bold">Prompt for {{ fresh.connection.name }}</span>
          <span class="sub">Shelf shows it once. The prompt holds the connection's secret, so paste it only into the agent. The secret reaches tags, lyrics, file names, history and authors.</span>
          <pre ref="promptEl" class="mono prompt">{{ fresh.prompt }}</pre>
          <span class="sub">The secret alone, for SHELF_AGENT_TOKEN</span><code ref="tokenEl" class="mono tok">{{ fresh.token }}</code>
          <div class="line g10 wrap">
            <button type="button" class="key sm sun" @click="copySecret(fresh, 'prompt')">Copy prompt</button>
            <button type="button" class="key sm" @click="copySecret(fresh, 'token')">Copy secret</button>
            <span v-if="copyNote" class="sub" role="status">{{ copyNote }}</span><span class="grow"></span>
            <template v-if="closing"><span class="sub" role="alert">Nothing copied yet, and Shelf shows it only once.</span><button type="button" class="key sm" @click="closeSecret(true)">Close anyway</button></template>
            <button v-else type="button" class="key sm" @click="doneSecret(true)">Done</button>
          </div>
        </div>
      </form>
      <p v-else class="t2 sm ag-form">Without Shelf sign-in, connections come from the shell: <code class="mono">shelf manage agents add &lt;name&gt;</code>. Listing and revoking work here.</p>
    </PartCard>
  </template>
</template>

<style scoped>
.rs .ag-gear { display: flex; flex-wrap: wrap; align-items: center; gap: 12px 18px; } .rs .ag-full { flex: 1 1 100%; }
.rs .ag-c :deep(.unit-body) { align-items: flex-start; } .rs .ag-c :deep(.plate h2) { overflow-wrap: anywhere; } .rs .ag-c.gone { opacity: .8; }
.rs .ag-side { flex: 1 1 260px; min-width: 0; } .rs .ag-form { flex: 1 1 640px; min-width: 0; }
.rs .smod .ag-side, .rs .smod .ag-form { flex: none; }
.rs .stks { display: flex; flex-wrap: wrap; gap: 6px; } .rs .jackbtn.idle { cursor: default; }
.rs .ops { display: flex; flex-direction: column; gap: 8px; margin: 0; padding: 0; border: 0; } .rs .ops legend { padding: 0 0 8px; }
.rs .op-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px 16px; } .rs .op-grid .rk-name, .rs .op-grid .rk-state { white-space: normal; }
.rs .secret { flex-direction: column; align-items: stretch; gap: 10px; border-color: var(--sun); }
.rs .tok, .rs .prompt { background: var(--field); border: 1px solid var(--ink); border-radius: 5px; color: var(--text); overflow-wrap: anywhere; }
.rs .tok { display: block; padding: 8px 10px; user-select: all; } .rs .prompt { max-height: 230px; margin: 0; padding: 10px; overflow: auto; white-space: pre-wrap; }
.rs .smod .ag-gear { justify-content: space-between; gap: 10px; } .rs .smod .msgbtn, .rs .smod .jackbtn { min-height: 54px; }
.rs .smod .fdbtn, .rs .smod .ag-rev { min-height: 46px; } .rs .smod .ag-rev { flex: 1 1 100%; } .rs .smod .secret .key.sm { min-height: 46px; } .rs .smod .op-grid { grid-template-columns: 1fr; gap: 2px; }
</style>
