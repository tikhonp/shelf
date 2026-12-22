<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { errorText } from '../api/client'
import { useFocusTrap, useNow, usePhone } from '../lib/async'
import { fillDigits, nextStep, startStep, type Step } from '../lib/signin'
import { useStatus } from '../stores/status'
import Icon from './Icon.vue'
import Meter from './Meter.vue'

const emit = defineEmits<{ close: [] }>()
const phone = usePhone(), now = useNow(), status = useStatus()
const step = ref<Step>(startStep(status.wrapper)), username = ref(''), password = ref('')
const digits = ref<string[]>(['', '', '', '', '', '']), boxes = ref<HTMLInputElement[]>([]), failure = ref(''), problem = ref(''), sending = ref(false)
const busy = computed(() => step.value === 'working' || step.value === 'code'), code = computed(() => digits.value.join(''))
const left = computed(() => { const d = status.wrapper?.code_deadline; return d ? Math.max(0, Math.ceil((Date.parse(d) - now.value) / 1000)) : 60 })
const countdown = computed(() => `${Math.floor(left.value / 60)}:${String(left.value % 60).padStart(2, '0')}`)
const storefront = computed(() => (status.wrapper?.storefront ?? '').toUpperCase())

watch(() => status.wrapper, (w) => {
  if (!w) return
  const next = nextStep(step.value, w); if (next === step.value) return
  if (next === 'failed') failure.value = w.error; if (next === 'done') password.value = ''; step.value = next
})
watch(left, (n) => { if (step.value === 'code' && n === 0 && status.wrapper?.code_deadline) step.value = 'timeout' })
let timer: ReturnType<typeof setInterval> | undefined
watch(busy, (on) => { clearInterval(timer); if (on) timer = setInterval(() => void status.loadWrapper(), 1000) }, { immediate: true })

async function signIn() {
  sending.value = true; problem.value = ''; step.value = 'working'
  try { status.applyWrapper(await status.login(username.value, password.value)) }
  catch (err) { step.value = 'credentials'; problem.value = errorText(err) } finally { sending.value = false }
}
async function confirm() {
  sending.value = true; problem.value = ''
  try { status.applyWrapper(await status.sendCode(code.value)) } catch (err) { problem.value = errorText(err) } finally { sending.value = false }
}
const typed = (at: number, e: Event) => { const el = e.target as HTMLInputElement, r = fillDigits(digits.value, at, el.value); digits.value = r.digits; el.value = r.digits[at] ?? ''; if (el.value) void nextTick(() => boxes.value[r.focus]?.focus()) }
const pasted = (at: number, e: ClipboardEvent) => { e.preventDefault(); const r = fillDigits(digits.value, at, e.clipboardData?.getData('text') ?? ''); digits.value = r.digits; void nextTick(() => boxes.value[r.focus]?.focus()) }
const back = (at: number, e: KeyboardEvent) => { if (e.key === 'Backspace' && !digits.value[at] && at > 0) boxes.value[at - 1]?.focus() }
const again = async () => { problem.value = ''; digits.value = ['', '', '', '', '', '']; if (busy.value) await status.restart().catch(() => {}); step.value = 'credentials' }
const tryAgain = () => { if (step.value === 'failed') password.value = ''; failure.value = ''; void again() }
const close = async () => { if (busy.value) await status.restart().catch(() => {}); emit('close') }
const dialogEl = ref<HTMLElement>()
useFocusTrap(dialogEl, () => void close())
onBeforeUnmount(() => { clearInterval(timer); password.value = '' })
</script>

<template>
  <div :class="phone ? 'stack' : 'scrim'">
    <section ref="dialogEl" class="win" :class="{ 'dlg sign-dlg': !phone }" role="dialog" aria-modal="true" aria-label="Apple Music sign-in">
      <div class="tb">
        <button v-if="phone" type="button" class="wbtn" aria-label="Back to Status" @click="close"><Icon name="back" /></button>
        <h2 class="ell">Apple Music sign-in</h2><span class="stripes"></span>
        <button v-if="!phone" type="button" class="wbtn" aria-label="Close" @click="close"><Icon name="close" /></button>
      </div>
      <div class="vscroll body">
        <form v-if="step === 'credentials'" class="col g16" @submit.prevent="signIn">
          <span class="px t3 small-h">Step 1 of 2</span><h3 class="ask">Sign the wrapper in to an Apple ID</h3>
          <label class="lbl-f">Apple ID<input v-model="username" class="input" type="email" autocomplete="username" required /></label>
          <label class="lbl-f">Password<input v-model="password" class="input" type="password" autocomplete="current-password" required /></label>
          <p class="t2 sm">Shelf passes the password to the wrapper and keeps no copy.</p>
          <p v-if="problem" class="bad-text sm" role="alert">{{ problem }}</p>
          <button type="submit" class="key sun lg block" :disabled="sending || !username || !password">Sign in</button>
        </form>
        <div v-else-if="step === 'working'" class="col g12"><div class="lcd lcd-state"><div class="lcd-l line g10"><span class="led run blink"></span>SIGNING IN</div></div><p class="t2 center">Apple is checking the Apple ID.</p></div>
        <form v-else-if="step === 'code'" class="col g16" @submit.prevent="confirm">
          <span class="px t3 small-h">Step 2 of 2</span><h3 class="ask">Enter the code sent to your Apple devices</h3>
          <fieldset class="plain-set"><legend class="sr">Six-digit code</legend><div class="digits"><input v-for="(d, i) in digits" :key="i" ref="boxes" class="digit" inputmode="numeric" :autocomplete="i === 0 ? 'one-time-code' : 'off'" :aria-label="`Digit ${i + 1}`" :value="d" @input="typed(i, $event)" @paste="pasted(i, $event)" @keydown="back(i, $event)" /></div></fieldset>
          <div class="line g12"><span class="vfd num">{{ countdown }}</span><Meter v-if="!phone" class="grow" :done="Math.ceil(left / 6)" :failed="0" :total="10" :running="false" :label="`${left} of 60 seconds left`" /><span v-else class="t2 sm">left to enter the code</span></div>
          <p class="t2 sm">Pasting the whole code into the first box fills all six.</p>
          <p v-if="problem" class="bad-text sm" role="alert">{{ problem }}</p>
          <button type="submit" class="key sun lg block" :disabled="sending || code.length !== 6">Confirm</button>
          <button type="button" class="key flat block" @click="again">Send a new code</button>
        </form>
        <div v-else-if="step === 'done'" class="col g16">
          <div class="lcd lcd-state"><div class="lcd-big">SIGNED IN</div><div class="lcd-l">STOREFRONT {{ storefront }}</div></div>
          <p class="center bold">Signed in, storefront {{ storefront }}</p><p class="t2 sm center">Apple Music can search and download again.</p>
          <button type="button" class="key sun block" @click="emit('close')">Done</button>
        </div>
        <div v-else class="col g12">
          <div class="lcd lcd-state"><div class="lcd-big" :class="{ num: step === 'timeout' }">{{ step === 'timeout' ? '0:00' : 'ERROR' }}</div><div class="lcd-l">{{ step === 'timeout' ? 'CODE TIMED OUT' : 'SIGN-IN FAILED' }}</div></div>
          <template v-if="step === 'timeout'"><p class="center bold">The code wasn't entered in time. Try again.</p><p class="t2 sm center">The wrapper waits 60 seconds for the code.</p></template>
          <div v-else class="term">{{ failure }}</div>
          <div class="line g12"><button type="button" class="key grow" @click="emit('close')">Close</button><button type="button" class="key sun grow" @click="tryAgain">Try again</button></div>
        </div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.rs .sign-dlg { max-width: 440px; } .rs .body { gap: 14px; padding: 18px 14px; } .rs .ask { font-size: 18px; font-weight: 700; line-height: 1.25; }
.rs .plain-set { margin: 0; padding: 0; border: 0; } .rs .digits { display: flex; justify-content: space-between; gap: 8px; }
.rs .digit { flex: 1; min-width: 0; max-width: 44px; height: 56px; padding: 0; text-align: center; background: var(--field); border: 1px solid var(--ink); border-radius: 6px; box-shadow: inset 1px 2px 4px rgba(0, 0, 0, .45); font: 600 26px var(--font); color: var(--text); }
@media (max-width: 360px) { .rs .tb { gap: 6px; } .rs .tb .stripes { display: none; } .rs .tb h2 { margin-right: auto; } }
</style>
