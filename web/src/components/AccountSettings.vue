<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { ApiError, errorText } from '../api/client'
import { usePhone } from '../lib/async'
import { shortDay } from '../lib/format'
import { addPasskey, passkeyLogin, supportsPasskeys } from '../lib/passkeys'
import { accountCall, useAuth, type Passkey } from '../stores/auth'
import { useEditor } from '../stores/editor'
import KeySwitch from './KeySwitch.vue'
import LibTip from './LibTip.vue'
import PartCard from './PartCard.vue'

const auth = useAuth(), editor = useEditor(), phone = usePhone(), passkeys = supportsPasskeys()
const key = ref<'on' | 'half' | 'off'>('on'), keys = ref<Passkey[]>([])
const current = ref(''), password = ref(''), confirm = ref(''), proof = ref(''), keyName = ref('')
const renaming = ref(''), newName = ref(''), error = ref(''), notice = ref(''), busy = ref(false), part = ref<'account' | 'passkeys' | 'password'>('passkeys')
const pending = ref<{ at: string; question: string; sub?: string; label: string; action: () => Promise<void> } | null>(null)
const lines = computed(() => [auth.account?.username?.toUpperCase() ?? '', `${keys.value.length} ${keys.value.length === 1 ? 'PASSKEY' : 'PASSKEYS'}`])

const passkeyError = (e: unknown) => e instanceof DOMException && e.name === 'NotAllowedError' ? 'Passkey prompt canceled.'
  : e instanceof DOMException && e.name === 'InvalidStateError' ? 'This device already has a passkey for this account. Add one from another device.' : errorText(e)
async function run(fn: () => Promise<void>, at: typeof part.value = 'passkeys') {
  error.value = ''; notice.value = ''; busy.value = true; part.value = at
  try { await fn() } catch (e) { error.value = passkeyError(e) } finally { busy.value = false }
}
const load = async () => { keys.value = (await accountCall<{ passkeys: Passkey[] }>('/passkeys', undefined, 'GET')).passkeys }
onMounted(() => { if (auth.provider === 'simple') void run(load) })
watch(() => auth.account?.id, (id) => { if (id) void run(load) })

const signOut = () => { if (key.value === 'on') { if (editor.kept > 0) key.value = 'half'; else leave() } }
const leave = () => { key.value = 'off'; void run(async () => { try { await auth.logout() } catch (e) { key.value = 'on'; throw e } }, 'account') }
const cancel = () => { pending.value = null; proof.value = '' }
const attempt = (ask: Omit<NonNullable<typeof pending.value>, 'action'>, action: () => Promise<void>) =>
  run(async () => { try { await action() } catch (e) { if (!(e instanceof ApiError) || e.status !== 403) throw e; proof.value = ''; pending.value = { ...ask, action } } })
const confirmAction = (usePasskey = false) => run(async () => {
  const action = pending.value?.action; if (!action) return
  if (usePasskey) await passkeyLogin(); else await accountCall('/verify', { password: proof.value })
  await action(); cancel()
})
async function changePassword() {
  if (password.value !== confirm.value) throw new Error('Passwords do not match')
  await accountCall('/password', { current_password: current.value, password: password.value })
  current.value = ''; password.value = ''; confirm.value = ''; auth.expired()
}
const startRename = (k: Passkey) => { renaming.value = k.id; newName.value = k.name; cancel() }
const add = async (name: string) => { await addPasskey(name); keyName.value = ''; await load() }
const remove = async (id: string) => { await accountCall(`/passkeys/${encodeURIComponent(id)}`, undefined, 'DELETE'); auth.expired() }
async function rename(id: string, name: string) {
  await accountCall(`/passkeys/${encodeURIComponent(id)}/name`, { name })
  const k = keys.value.find((x) => x.id === id); if (k) k.name = name
  renaming.value = ''; notice.value = 'Passkey name saved.'
}
</script>

<template>
  <template v-if="auth.provider === 'simple'">
    <PartCard name="Account" lamp="ok" note="Shelf sign-in" :lines="lines">
      <button class="keyout" type="button" :data-on="key" :disabled="busy" aria-label="Sign out of Shelf" @click="signOut"><KeySwitch :width="120" :on="key !== 'off'" :half="key === 'half'" /><span class="ko-name" aria-hidden="true">Sign out</span></button>
      <div v-if="key === 'half'" class="note ko-ask" role="group" aria-label="Sign out with staged edits">
        <strong>Sign out with {{ editor.kept }} staged {{ editor.kept === 1 ? 'edit' : 'edits' }}?</strong>
        <span class="sub">They are in the Library and haven't been saved. Signing out drops them.</span>
        <div class="line g10 wrap act-row"><button class="key" :class="{ sm: !phone }" type="button" :disabled="busy" @click="key = 'on'">Keep editing</button><button class="key sun" :class="{ sm: !phone }" type="button" :disabled="busy" @click="leave">Sign out</button></div>
      </div>
      <p v-if="error && part === 'account'" class="bad-text" role="alert">{{ error }}</p>
    </PartCard>
    <PartCard name="Passkeys" :lamp="keys.length ? 'ok' : 'off'" :note="phone ? `${keys.length} on this account` : 'Sign in without the password'" :lines="[]">
      <div class="col g14 account-content">
        <p v-if="error && part === 'passkeys'" class="bad-text" role="alert">{{ error }}</p>
        <p v-if="notice && part === 'passkeys'" class="t2" role="status">{{ notice }}</p>
        <p v-if="!keys.length">No passkeys added.</p>
        <ul v-else class="passkeys" aria-label="Passkeys">
          <li v-for="k in keys" :key="k.id" class="passkey-row">
            <svg v-if="!phone" width="34" height="34" viewBox="0 0 34 34" aria-hidden="true"><circle cx="11" cy="17" r="8" fill="var(--key)" stroke="var(--key-edge)" stroke-width="1.5" /><circle cx="11" cy="17" r="3" fill="var(--win-2)" /><path d="M19 15h13v4h-3v4h-3v-4h-7z" fill="var(--key)" stroke="var(--key-edge)" stroke-width="1.5" /></svg>
            <form v-if="renaming === k.id" class="pk-rename" @submit.prevent="attempt({ at: k.id, question: `Rename ${k.name}?`, label: 'Rename' }, () => rename(k.id, newName))">
              <label class="lbl-f">Passkey name<input v-model="newName" class="input" maxlength="64" required /></label>
              <div class="line g10 pk-keys"><button class="key" :class="{ sm: !phone }" type="button" :disabled="busy" @click="renaming = ''">Cancel</button><button class="key" :class="{ sm: !phone }" type="submit" :disabled="busy">Save</button></div>
            </form>
            <template v-else>
              <span class="col grow"><span class="pk-name">{{ k.name }}</span><span class="sub">Added {{ shortDay(k.created_at) }} · {{ k.last_used_at ? `used ${shortDay(k.last_used_at)}` : 'not used yet' }}</span></span>
              <div class="line g10 pk-keys">
                <button class="key" :class="{ sm: !phone }" type="button" :disabled="busy" @click="startRename(k)">Rename</button>
                <button class="key" :class="{ sm: !phone }" type="button" :disabled="busy" @click="renaming = ''; attempt({ at: k.id, question: `Remove ${k.name}?`, sub: 'Removing a passkey signs you out here.', label: 'Remove' }, () => remove(k.id))">Remove</button>
              </div>
            </template>
            <form v-if="pending?.at === k.id" class="note pk-ask" :aria-label="pending.question" @submit.prevent="confirmAction()">
              <div class="col g8 pk-ask-t"><strong>{{ pending.question }}</strong><span v-if="pending.sub" class="sub">{{ pending.sub }}</span><label class="lbl-f">Password<input v-model="proof" class="input" type="password" autocomplete="current-password" /></label></div>
              <div class="line g10 wrap pk-ask-keys"><button class="key" :class="{ sm: !phone }" type="button" :disabled="busy" @click="cancel">Cancel</button><span class="grow"></span><button v-if="passkeys && keys.length" class="key" :class="{ sm: !phone }" type="button" :disabled="busy" @click="confirmAction(true)">Confirm with a passkey</button><button class="key sun" :class="{ sm: !phone }" type="submit" :disabled="busy || !proof">{{ pending.label }}</button></div>
            </form>
          </li>
        </ul>
        <form v-if="passkeys" class="pk-add" @submit.prevent="attempt({ at: 'add', question: 'Add a passkey?', label: 'Add passkey' }, () => add(keyName))">
          <label class="lbl-f grow">New passkey name<input v-model="keyName" class="input" maxlength="64" placeholder="Work laptop" required /></label>
          <button class="key" :class="{ block: phone }" type="submit" :disabled="busy">Add passkey</button>
        </form>
        <p v-else>Passkeys are unavailable in this browser.</p>
        <form v-if="pending?.at === 'add'" class="note pk-ask" :aria-label="pending.question" @submit.prevent="confirmAction()">
          <div class="col g8 pk-ask-t"><strong>{{ pending.question }}</strong><label class="lbl-f">Password<input v-model="proof" class="input" type="password" autocomplete="current-password" /></label></div>
          <div class="line g10 wrap pk-ask-keys"><button class="key" :class="{ sm: !phone }" type="button" :disabled="busy" @click="cancel">Cancel</button><span class="grow"></span><button v-if="passkeys && keys.length" class="key" :class="{ sm: !phone }" type="button" :disabled="busy" @click="confirmAction(true)">Confirm with a passkey</button><button class="key sun" :class="{ sm: !phone }" type="submit" :disabled="busy || !proof">{{ pending.label }}</button></div>
        </form>
      </div>
    </PartCard>
    <PartCard name="Password" lamp="ok" note="8 to 128 characters" :lines="[]">
      <form class="col g14 account-content" @submit.prevent="run(changePassword, 'password')">
        <p v-if="error && part === 'password'" class="bad-text" role="alert">{{ error }}</p>
        <input type="text" name="username" :value="auth.account?.username" autocomplete="username" hidden />
        <div class="pw-fields">
          <label class="lbl-f">Current<input v-model="current" class="input" type="password" autocomplete="current-password" required /></label>
          <label class="lbl-f">New<input v-model="password" class="input" type="password" autocomplete="new-password" minlength="8" required /></label>
          <label class="lbl-f">New, again<input v-model="confirm" class="input" type="password" autocomplete="new-password" minlength="8" required /></label>
        </div>
        <div><button class="key" :class="{ block: phone }" type="submit" :disabled="busy"><LibTip title="Change password" note="Every session ends, this one too, and you sign in again with the new password.">Change password</LibTip></button></div>
      </form>
    </PartCard>
  </template>
</template>

<style scoped>
.rs .account-content { flex: 1 1 560px; } .rs .smod .account-content { flex: none; }
.rs .ko-ask { flex: 1 1 320px; flex-direction: column; gap: 8px; border-color: var(--sun); }
.rs .passkeys { list-style: none; margin: 0; padding: 0; border-top: 1px solid var(--line); }
.rs .passkey-row { display: flex; flex-wrap: wrap; align-items: center; gap: 14px; padding: 12px 0; border-bottom: 1px solid var(--line); }
.rs .pk-name { font-weight: 600; overflow-wrap: anywhere; }
.rs .pk-rename { flex: 1; display: flex; flex-wrap: wrap; align-items: flex-end; gap: 10px; } .rs .pk-rename .lbl-f { flex: 1 1 220px; }
.rs .pk-ask { flex: 1 1 100%; flex-wrap: wrap; align-items: flex-end; gap: 10px; border-color: var(--sun); } .rs .pk-ask-t { flex: 1 1 260px; }
.rs .pk-add { display: flex; align-items: flex-end; gap: 12px; } .rs .pw-fields { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; }
.rs .unit .input { height: 40px; } .rs .smod .key { min-height: 46px; }
.rs .smod .passkey-row { flex-direction: column; align-items: stretch; gap: 10px; } .rs .smod .pk-keys > .key, .rs .smod .act-row > .key { flex: 1; }
.rs .smod .pk-ask-keys { flex-direction: column; width: 100%; } .rs .smod .pk-ask-keys .grow { display: none; }
.rs .smod .pk-add { flex-direction: column; align-items: stretch; } .rs .smod .pw-fields { grid-template-columns: 1fr; }
</style>
