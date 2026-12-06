import { ApiError } from '../api/client'

export type SignState = 'checking' | 'noanswer' | 'setup' | 'create' | 'creating' | 'differ' | 'short' | 'taken' | 'out' | 'ended' | 'busy' | 'waiting' | 'wrong' | 'many' | 'canceled' | 'failed' | 'hello'
export interface SignDisplay { lines: string[]; tone: '' | 'err' | 'warn' }
export const failed = (e: unknown): SignState =>
  e instanceof DOMException && (e.name === 'NotAllowedError' || e.name === 'AbortError') ? 'canceled' : e instanceof ApiError && e.status === 401 ? 'wrong' : e instanceof ApiError && e.status === 429 ? 'many' : 'failed'
export const edits = (n: number) => (n === 0 ? 'SIGN IN TO GO ON' : `${n} ${n === 1 ? 'EDIT' : 'EDITS'} KEPT`)
export function display(s: SignState, o: { name?: string; passkeys?: boolean; kept?: number } = {}): SignDisplay {
  const name = (o.name || '').toUpperCase()
  const map: Record<SignState, [string[], SignDisplay['tone']]> = {
    checking: [['CHECKING ACCESS'], ''], noanswer: [['NO ANSWER', 'TRY AGAIN'], 'err'],
    setup: [['NO ACCOUNTS', 'ADD ONE ON THE SERVER'], ''], create: [['NO ACCOUNTS YET', 'CREATE THE FIRST ONE'], ''],
    creating: [['CREATING', name], ''], differ: [['PASSWORDS DIFFER', 'TYPE THEM AGAIN'], 'err'],
    short: [['PASSWORD TOO SHORT', '8 CHARACTERS OR MORE'], 'err'], taken: [['USERNAME TAKEN', 'SIGN IN INSTEAD'], 'err'],
    out: [['SIGNED OUT', o.passkeys ? 'PASSWORD OR PASSKEY' : 'PASSWORD'], ''], ended: [['SESSION ENDED', edits(o.kept ?? 0)], 'warn'],
    busy: [['CHECKING', name], ''], waiting: [['WAITING FOR', 'YOUR PASSKEY'], ''],
    wrong: [['WRONG USERNAME', 'OR PASSWORD'], 'err'], many: [['TOO MANY TRIES', 'TRY AGAIN LATER'], 'err'],
    canceled: [['PASSKEY CANCELED', 'USE THE PASSWORD'], 'warn'], failed: [["CAN'T SIGN IN", 'TRY AGAIN'], 'err'],
    hello: [[`HELLO, ${name}`, 'OPENING THE LIBRARY'], ''],
  }
  const [lines, tone] = map[s]; return { lines, tone }
}
export const reducedMotion = () => window.matchMedia?.('(prefers-reduced-motion: reduce)').matches ?? false
