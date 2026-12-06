import type { Wrapper } from '../api/types'

export type Step = 'credentials' | 'working' | 'code' | 'done' | 'failed' | 'timeout'

export function nextStep(step: Step, w: Wrapper): Step {
  if (step === 'credentials' || step === 'done' || step === 'failed' || step === 'timeout') return step
  if (w.state === 'awaiting_code') return 'code'
  if (w.state === 'signing_in' || w.state === 'starting') return 'working'
  if (w.state === 'running') return 'done'
  if (w.state === 'error') return /2FA code timeout/.test(w.error) ? 'timeout' : 'failed'
  return step
}

export const startStep = (w: Wrapper | null): Step =>
  w?.state === 'awaiting_code' ? 'code' : w?.state === 'signing_in' ? 'working' : 'credentials'

export function fillDigits(digits: string[], at: number, text: string): { digits: string[]; focus: number } {
  const out = [...digits]
  const clean = text.replace(/\D/g, '')
  let i = at
  for (const c of clean) { if (i > 5) break; out[i++] = c }
  if (clean === '') out[at] = ''
  return { digits: out, focus: Math.min(i, 5) }
}
