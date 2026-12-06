import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { listOf, type Connection, type Setup } from '../api/agents'
import { errorText, get, post } from '../api/client'
import { runBusy } from '../lib/async'
import { useInbox } from './inbox'

export interface Created { connection: Connection; token: string; prompt: string; renewed: boolean }

export const useAgents = defineStore('agents', () => {
  const connections = ref<Connection[]>([]), setup = ref<Setup | null>(null), error = ref(''), busy = ref(false), created = ref<Created | null>(null)
  let createSeq = 0
  const inbox = useInbox(), canCreate = computed(() => !!inbox.info?.can_create_connections && inbox.info.accounts === 'simple')
  const loadConnections = async () => { error.value = ''; try { connections.value = listOf<Connection>(await get<unknown>('/api/inbox/connections'), 'connections') } catch (err) { error.value = errorText(err) } }
  async function load() {
    error.value = ''
    const [c, s] = await Promise.allSettled([get<unknown>('/api/inbox/connections'), get<Setup>('/api/inbox/setup')])
    if (c.status === 'fulfilled') connections.value = listOf<Connection>(c.value, 'connections'); else error.value = errorText(c.reason)
    if (s.status === 'fulfilled') setup.value = s.value; else error.value ||= errorText(s.reason)
  }
  const mutate = async (fn: () => Promise<void>) => (await runBusy(busy, error, async () => { await fn(); return true })) ?? false
  const create = (name: string, operations: string[]) => !canCreate.value ? ((error.value = 'Create connections with shelf manage agents add <name>.'), Promise.resolve(false))
    : mutate(async () => { const seq = ++createSeq, ans = await post<Omit<Created, 'renewed'>>('/api/inbox/connections', { name, operations }); if (seq === createSeq) created.value = { ...ans, renewed: false }; await load(); void inbox.detect() })
  const renew = (id: number) => !canCreate.value ? ((error.value = `Get a new secret with shelf manage agents secret ${id}.`), Promise.resolve(false))
    : mutate(async () => { const seq = ++createSeq, ans = await post<Omit<Created, 'renewed'>>(`/api/inbox/connections/${id}/secret`); if (seq === createSeq) created.value = { ...ans, renewed: true }; await load() })
  const revoke = (id: number) => mutate(async () => { await post(`/api/inbox/connections/${id}/revoke`); if (created.value?.connection.id === id) created.value = null; await load() })
  const forget = () => { ++createSeq; created.value = null }

  return { connections, setup, error, busy, created, canCreate, load, loadConnections, create, renew, revoke, forget }
})
