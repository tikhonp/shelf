import { computed, ref } from 'vue'
import { defineStore } from 'pinia'
import { ApiError, request } from '../api/client'

export interface Account { id: number; username: string }
export interface AuthStatus { provider: 'none' | 'simple'; account: Account | null; setup_needed: boolean; setup_ui?: boolean }
export interface Passkey { id: string; name: string; created_at: string; last_used_at: string | null }
export const browser = { reload: () => window.location.reload() }

export async function accountCall<T>(path: string, body?: unknown, method = 'POST'): Promise<T> {
  try {
    return await request<T>(`/api/auth${path}`, {
      method, cache: 'no-store',
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    }, true)
  } catch (err) { if (err instanceof ApiError && err.status === 401 && path !== '') void useAuth().check().catch(() => {}); throw err }
}

export const useAuth = defineStore('auth', () => {
  const ready = ref(false), provider = ref<'none' | 'simple'>('none'), account = ref<Account | null>(null)
  const setupNeeded = ref(false), setupUI = ref(false), error = ref(''), mounted = ref(false)
  const previousID = ref<number | null>(null), previousName = ref('')
  const locked = computed(() => ready.value && provider.value === 'simple' && !account.value)
  let checking: Promise<void> | null = null

  function signedIn(v: AuthStatus) {
    if (v.account && previousID.value !== null && v.account.id !== previousID.value) { browser.reload(); return }
    provider.value = v.provider; account.value = v.account; setupNeeded.value = v.setup_needed; setupUI.value = !!v.setup_ui; ready.value = true
    if (v.account) { previousID.value = v.account.id; previousName.value = v.account.username }
    if (v.provider === 'none' || v.account) mounted.value = true
  }
  const check = () => checking ?? (checking = accountCall<AuthStatus>('', undefined, 'GET').then((v) => { signedIn(v); error.value = '' }).catch((e) => { error.value = e instanceof Error ? e.message : 'Cannot check account access'; throw e }).finally(() => { checking = null }))
  const expired = () => { if (provider.value === 'simple') account.value = null }
  const postAuth = async (path: string, username: string, password: string, apply = true) => { const v = await accountCall<AuthStatus>(path, { username, password }); if (apply) signedIn(v); return v }
  const login = (u: string, p: string, apply = true) => postAuth('/login', u, p, apply)
  const setup = (u: string, p: string, apply = true) => postAuth('/setup', u, p, apply)
  const logout = async () => { await accountCall('/logout'); browser.reload() }

  return { ready, provider, account, setupNeeded, setupUI, error, mounted, previousID, previousName, locked, check, expired, signedIn, login, setup, logout }
})
