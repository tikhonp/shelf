<script setup lang="ts">
import { computed, nextTick, onMounted, onScopeDispose, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { ApiError } from '../api/client'
import { display, failed, reducedMotion, type SignState } from '../lib/account'
import { useKeyboard, useNow, usePhone } from '../lib/async'
import { clock } from '../lib/format'
import { passkeyLogin, supportsPasskeys } from '../lib/passkeys'
import { browser, useAuth, type AuthStatus } from '../stores/auth'
import { useEditor } from '../stores/editor'
import { useTheme } from '../stores/theme'
import KeySwitch from './KeySwitch.vue'

const props = defineProps<{ mode: 'desk' | 'dialog' }>()
const auth = useAuth(), theme = useTheme(), editor = useEditor(), phone = usePhone(), keyboard = useKeyboard(), route = useRoute(), now = useNow()
const passkeys = supportsPasskeys(), known = auth.previousName
const username = ref(props.mode === 'dialog' ? known : ''), other = ref(!known), password = ref(''), repeat = ref('')
const usernameEl = ref<HTMLInputElement>(), passwordEl = ref<HTMLInputElement>(), newEl = ref<HTMLInputElement>(), repeatEl = ref<HTMLInputElement>()
const bodyEl = ref<HTMLElement>(), dialog = ref<HTMLDialogElement>()
const state = ref<SignState>(props.mode === 'dialog' ? 'ended' : 'out'), on = ref(false), lit = ref(0)
let abort: AbortController | null = null, fromX: number | null = null, dragged = false
const timers: ReturnType<typeof setTimeout>[] = [], wait = (ms: number) => new Promise<void>((r) => timers.push(setTimeout(r, ms)))
onScopeDispose(() => { timers.forEach(clearTimeout); abort?.abort() })

function keepKeyInView() {
  const body = bodyEl.value, key = body?.querySelector<HTMLElement>('form button[type="submit"]')
  if (!body || !key || !keyboard.value) return
  const over = key.getBoundingClientRect().bottom + 10 - body.getBoundingClientRect().bottom
  if (over > 0) body.scrollTop += over
}
watch(keyboard, () => void nextTick(keepKeyInView))
onMounted(() => {
  if (props.mode === 'dialog') { dialog.value?.showModal(); void nextTick(() => (other.value ? usernameEl : passwordEl).value?.focus()) }
  else keepKeyInView()
})

const openings: [string, string][] = [['/library', 'THE LIBRARY'], ['/inbox', 'THE INBOX'], ['/search', 'SEARCH'], ['/downloads', 'DOWNLOADS'], ['/status', 'STATUS']]
const opening = computed(() => (openings.find(([to]) => route.path.startsWith(to)) ?? openings[0]!)[1])
const phase = computed<SignState>(() => props.mode === 'dialog' ? state.value : !auth.ready ? (auth.error ? 'noanswer' : 'checking') : auth.setupNeeded ? (auth.setupUI ? (state.value === 'out' ? 'create' : state.value) : 'setup') : state.value)
const shown = computed(() => { const d = display(phase.value, { name: username.value, passkeys, kept: editor.kept }); if (phase.value === 'hello') d.lines[1] = `OPENING ${opening.value}`; return d })
const form = computed(() => auth.ready && !auth.setupNeeded), creating = computed(() => auth.ready && auth.setupNeeded && auth.setupUI)
const busy = computed(() => ['busy', 'creating', 'waiting', 'hello'].includes(state.value))
const slideOn = computed(() => state.value === 'waiting' || on.value), slideDisabled = computed(() => state.value === 'busy' || state.value === 'hello')

async function powerUp(v: AuthStatus, passkey: boolean) {
  state.value = 'hello'; on.value = passkey
  if (reducedMotion()) { auth.signedIn(v); return }
  for (let i = 1; i <= 3; i++) { await wait(260); lit.value = i }
  await wait(260); auth.signedIn(v)
}
async function signIn(passkey = false) {
  if (busy.value) return
  state.value = passkey ? 'waiting' : 'busy'; if (passkey) abort = new AbortController()
  try {
    if (props.mode === 'dialog') { if (passkey) await passkeyLogin(true, abort!.signal); else await auth.login(username.value, password.value) }
    else {
      const v = passkey ? await passkeyLogin(false, abort!.signal) : await auth.login(username.value, password.value, false)
      if (!passkey) password.value = ''; if (passkey && v.account) username.value = v.account.username
      await powerUp(v, passkey)
    }
  } catch (e) { state.value = failed(e); if (!passkey && state.value === 'wrong') void nextTick(() => passwordEl.value?.focus()) }
  finally { if (props.mode === 'dialog' || !passkey) password.value = ''; abort = null }
}
async function create() {
  if (busy.value) return
  const short = [...password.value].length < 8
  if (short || password.value !== repeat.value) {
    state.value = short ? 'short' : 'differ'; if (short) password.value = ''; repeat.value = ''
    void nextTick(() => (short ? newEl : repeatEl).value?.focus()); return
  }
  state.value = 'creating'
  try { await powerUp(await auth.setup(username.value, password.value, false), false) }
  catch (e) { state.value = e instanceof ApiError && e.status === 409 ? 'taken' : failed(e); if (state.value === 'taken') void auth.check().catch(() => {}) }
  finally { password.value = ''; repeat.value = '' }
}
const slide = () => { if (state.value === 'waiting') abort?.abort(); else void signIn(true) }
const slideEvents = {
  pointerdown: (e: PointerEvent) => { fromX = e.clientX; dragged = false },
  pointermove: (e: PointerEvent) => { if (fromX === null || slideDisabled.value) return; const d = e.clientX - fromX; if ((!slideOn.value && d > 24) || (slideOn.value && d < -24)) { dragged = true; fromX = null; slide() } },
  pointerup: () => { fromX = null }, pointercancel: () => { fromX = null },
  click: () => { if (dragged) { dragged = false; return }; if (!slideDisabled.value) slide() },
}
const notMe = () => { other.value = true; username.value = ''; void nextTick(() => usernameEl.value?.focus()) }
</script>

<template>
  <dialog v-if="mode === 'dialog'" ref="dialog" class="account-dialog rs" :class="{ day: theme.day }" aria-labelledby="account-login-title" @cancel.prevent>
    <section class="win">
      <div class="tb"><h1 id="account-login-title">Sign in again</h1><span class="stripes"></span></div>
      <form class="col g12 pad" @submit.prevent="signIn()">
        <div :key="shown.tone === 'err' ? 'alert' : 'status'" class="lcd account-lcd" :class="shown.tone" :role="shown.tone === 'err' ? 'alert' : 'status'"><div v-for="(l, i) in shown.lines" :key="i" class="lcd-l">{{ l }}</div></div>
        <div class="col g4">
          <label class="lbl-f">Username<input ref="usernameEl" v-model="username" class="input" name="username" autocomplete="username webauthn" autocapitalize="none" spellcheck="false" required maxlength="32" :readonly="!other || busy" /></label>
          <button v-if="!other" class="link sm start" type="button" @click="notMe">Not {{ known }}?</button>
        </div>
        <label class="lbl-f">Password<input ref="passwordEl" v-model="password" class="input" name="password" type="password" autocomplete="current-password" required :readonly="busy" /></label>
        <button class="key sun block" type="submit" :class="{ pressed: state === 'busy' }" :disabled="busy">Sign in</button>
        <div v-if="passkeys" class="acct-pk account-pk">
          <button type="button" class="slide row" role="switch" :aria-checked="slideOn" :aria-disabled="slideDisabled || undefined" aria-label="Sign in with a passkey" v-on="slideEvents"><span class="sl-name">Passkey</span><span class="sl-row"><span class="sl-t off">OFF</span><span class="sl-track"><span class="sl-cap"></span></span><span class="sl-t on">ON</span></span></button>
        </div>
      </form>
    </section>
  </dialog>

  <div v-else class="rs desk acct-desk" :class="{ day: theme.day, console: !phone, 'acct-phone': phone }">
    <main :class="phone ? 'stack acct-stack' : 'acct-main'" :style="phone ? { bottom: `${keyboard + 10}px` } : undefined" :data-keyboard="phone && keyboard > 0 || undefined">
      <div v-if="!phone" class="win unit acct-blank" aria-hidden="true"><div class="unit-body"><span class="vents"></span></div></div>
      <section class="win acct-unit" :class="{ unit: !phone }" aria-labelledby="acct-h">
        <h1 id="acct-h" class="sr">{{ creating ? 'Create the first Music Shelf account' : 'Sign in to Music Shelf' }}</h1>
        <div ref="bodyEl" :class="phone ? 'vscroll acct-body' : 'unit-body acct-body'" @focusin="keepKeyInView">
          <div v-if="!phone && form && passkeys" class="acct-left">
            <KeySwitch :on="on" press @press="slide" />
            <button type="button" class="slide acct-slide" role="switch" :aria-checked="slideOn" :aria-disabled="slideDisabled || undefined" aria-label="Sign in with a passkey" v-on="slideEvents"><span class="sl-name">Passkey</span><span class="sl-row"><span class="sl-t off">OFF</span><span class="sl-track"><span class="sl-cap"></span></span><span class="sl-t on">ON</span></span></button>
          </div>
          <div class="col g16 grow">
            <div :key="shown.tone === 'err' ? 'alert' : 'status'" class="lcd acct-lcd" :class="shown.tone" :role="shown.tone === 'err' ? 'alert' : 'status'"><div class="lcd-l dim">MUSIC SHELF</div><div v-for="(l, i) in shown.lines" :key="i" class="lcd-l">{{ l }}</div></div>
            <div v-if="phase === 'hello'" class="line g10 center-row acct-lamps" aria-hidden="true"><span v-for="i in 3" :key="i" class="led" :class="lit >= i ? 'ok' : 'off'"></span><span class="vfd num">{{ clock(now) }}</span></div>
            <form v-else-if="form" class="col g14" @submit.prevent="signIn()">
              <label class="lbl-f">Username<input v-model="username" class="input" name="username" autocomplete="username webauthn" autocapitalize="none" spellcheck="false" required maxlength="32" autofocus :readonly="busy" /></label>
              <label class="lbl-f">Password<input ref="passwordEl" v-model="password" class="input" name="password" type="password" autocomplete="current-password" required :readonly="busy" /></label>
              <button class="key sun lg block" type="submit" :class="{ pressed: state === 'busy' }" :disabled="busy">Sign in</button>
            </form>
            <form v-else-if="creating" class="col g14" @submit.prevent="create">
              <label class="lbl-f">Username<input v-model="username" class="input" name="username" autocomplete="username" autocapitalize="none" spellcheck="false" required maxlength="32" pattern="[A-Za-z0-9._\-]+" title="Letters, digits, dots, underscores and hyphens" autofocus :readonly="busy" /></label>
              <label class="lbl-f">Password<input ref="newEl" v-model="password" class="input" name="password" type="password" autocomplete="new-password" required :readonly="busy" /></label>
              <label class="lbl-f">Repeat password<input ref="repeatEl" v-model="repeat" class="input" name="password2" type="password" autocomplete="new-password" required :readonly="busy" /></label>
              <button class="key sun lg block" type="submit" :class="{ pressed: state === 'creating' }" :disabled="busy">Create account</button>
            </form>
            <template v-else-if="phase === 'setup'"><p class="sm">Run this in the server's terminal, then reload the page.</p><pre class="term"><span class="ts">$</span> shelf manage users add &lt;username&gt;</pre><button class="key block" type="button" @click="browser.reload()">Reload</button></template>
            <button v-else-if="phase === 'noanswer'" class="key sun lg block" type="button" @click="auth.check().catch(() => {})">Try again</button>
            <div v-if="phone && form && passkeys" class="acct-pk">
              <button type="button" class="slide row" role="switch" :aria-checked="slideOn" :aria-disabled="slideDisabled || undefined" aria-label="Sign in with a passkey" v-on="slideEvents"><span class="sl-name">Passkey</span><span class="sl-row"><span class="sl-t off">OFF</span><span class="sl-track"><span class="sl-cap"></span></span><span class="sl-t on">ON</span></span></button>
            </div>
          </div>
        </div>
      </section>
      <div v-if="!phone" class="win unit acct-blank" aria-hidden="true"><div class="unit-body"><span class="vents"></span></div></div>
    </main>
  </div>
</template>

<style>
.account-dialog.rs { position: fixed; inset: 0; margin: auto; width: min(440px, calc(100% - 24px)); height: fit-content; min-height: 0; max-height: calc(100dvh - 24px); padding: 0; border: none; background: transparent; color: var(--text); }
.account-dialog::backdrop { background: var(--scrim, rgba(4, 6, 10, .62)); }
.account-dialog.day::backdrop { background: var(--scrim, rgba(30, 26, 18, .35)); }
@media (max-width: 719px) { .account-dialog.rs { margin: 12px auto auto; } }
</style>

<style scoped>
.rs.acct-desk { display: flex; flex-direction: column; min-height: 100dvh; }
.rs .acct-main { flex: 1; display: flex; flex-direction: column; justify-content: center; align-items: center; gap: 12px; padding: 0 var(--gutter) 40px; }
.rs .acct-blank, .rs .acct-unit.unit { width: min(780px, 100%); flex: none; }
.rs .acct-blank { height: 58px; } .rs .acct-blank .unit-body { justify-content: center; align-content: center; padding: 0 18px; }
.rs .vents { display: block; width: min(420px, 100%); height: 16px; border-radius: 3px; background: repeating-linear-gradient(90deg, #0A0C10 0 4px, transparent 4px 14px); opacity: .75; }
.rs .acct-unit .unit-body.acct-body { flex-wrap: nowrap; align-items: stretch; gap: 22px 30px; padding: 22px 24px; }
.rs .acct-left { width: 214px; flex: none; display: flex; flex-direction: column; align-items: center; gap: 12px; }
.rs .acct-slide { margin-top: auto; align-items: center; padding-bottom: 6px; }
.rs .acct-lcd, .rs .account-lcd { flex: none; justify-content: center; } .rs .acct-lcd { min-height: 86px; } .rs .account-lcd { min-height: 58px; }
.rs .center-row { justify-content: center; } .rs .acct-pk { border-top: 1px solid var(--line); }
.rs .acct-stack { top: 10px; justify-content: center; } .rs .acct-stack[data-keyboard] { justify-content: flex-start; } .rs .acct-stack > .acct-unit { flex: 0 1 auto; }
.rs.acct-phone .acct-body { gap: 14px; padding: 16px 14px; } .rs.acct-phone .acct-lcd { min-height: 80px; }
</style>
