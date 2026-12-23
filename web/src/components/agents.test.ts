import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, expect, test, vi } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'
import { compileStyle, parse } from 'vue/compiler-sfc'
import type { Connection } from '../api/agents'
import parts from '../styles/parts.css?raw'
import AgentsPanel from './AgentsPanel.vue'
import panelSource from './AgentsPanel.vue?raw'
import { useAgents } from '../stores/agents'
import { useInbox } from '../stores/inbox'
import { Reply, stubApi } from '../testing/api'

const hour = 3600_000
const at = (ago: number) => new Date(Date.now() - ago).toISOString()
const conn = (id: number, over: Partial<Connection> = {}): Connection => ({
  id, name: `Agent ${id}`, operations: ['library.read', 'history.read'], created_by: 'CLI', created_at: '2026-11-09T10:00:00Z',
  last_used_at: null, revoked_at: null, revoke_reason: '', revoked_by: '', last_run_at: null, proposals: 0, rules: 0, ...over,
})
const setup = { api_base: 'https://x/api/agent/v1', review_base: 'https://x', prompt: 'NO SECRET', operations: [{ name: 'library.read', summary: '' }, { name: 'covers.upload', summary: '' }] }
const info = { pending: 5, changes_requested: 0, connections: 1, accounts: 'simple', can_create_connections: true }

beforeEach(() => {
  setActivePinia(createPinia())
  vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener() {}, removeEventListener() {} }))
})

async function mountPanel(routes: Record<string, unknown>) {
  const calls = stubApi({ '/api/inbox': info, '/api/inbox/setup': setup, ...routes })
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:p(.*)*', component: { template: '<div />' } }] })
  await useInbox().detect()
  const w = mount(AgentsPanel, { attachTo: document.body, global: { plugins: [router] } })
  await flushPromises()
  return { w, calls }
}
const unit = (w: Awaited<ReturnType<typeof mountPanel>>['w'], name: string) => w.find(`section[aria-label="${name}"]`)

test('each connection has a unit with its facts, and the Inbox lamp glows while proposals wait', async () => {
  const { w } = await mountPanel({ '/api/inbox/connections': [
    conn(1, { name: 'Claude at home', last_run_at: at(3 * 60_000), proposals: 3, rules: 1 }),
    conn(2, { name: 'Old laptop', revoked_at: at(49 * hour), revoked_by: 'tikhon', revoke_reason: 'user', proposals: 0 }),
    conn(3, { name: 'New one' }),
  ] })
  expect(unit(w, 'Agents').text()).toContain('2 CONNECTED')
  expect(unit(w, 'Agents').text()).toContain('3 PROPOSALS PENDING')
  expect(w.find('.msgbtn').attributes('data-lit')).toBe('')
  expect(w.find('.msgbtn').attributes('aria-label')).toBe('Open the Inbox, proposals wait')
  const home = unit(w, 'Claude at home')
  expect(home.find('.sub').text()).toBe('Added by CLI on 9 Nov')
  expect(home.text()).toContain('LAST RUN 3 MINUTES AGO')
  expect(home.text()).toContain('3 PROPOSALS · 1 RULE')
  expect(home.findAll('.stk').map((s) => s.text())).toEqual(['Read the library', 'History'])
  expect(unit(w, 'New one').text()).toContain('NOT USED YET')
  expect(unit(w, 'New one').text()).toContain('0 PROPOSALS')
  // Revoked units are hidden by default until revealed from the Agents card.
  expect(unit(w, 'Old laptop').exists()).toBe(false)
  expect(w.findAll('section').map((s) => s.attributes('aria-label'))).toEqual(['Agents', 'Claude at home', 'New one', 'Connect'])
  const toggle = () => unit(w, 'Agents').find('button.ag-rev')
  expect(toggle().text()).toBe('Show 1 revoked')
  expect(toggle().attributes('aria-expanded')).toBe('false')
  await toggle().trigger('click')
  const old = unit(w, 'Old laptop')
  expect(old.classes()).toContain('gone')
  expect(old.find('.plate .sub').text()).toBe('Revoked by tikhon')
  expect(old.text()).toContain('REVOKED 2 DAYS AGO')
  expect(old.find('button.jackbtn').exists()).toBe(false)
  expect(old.find('[data-jack]').attributes('data-jack')).toBe('out')
  // Revoked units follow the active ones, and Connect comes last.
  expect(w.findAll('section').map((s) => s.attributes('aria-label'))).toEqual(['Agents', 'Claude at home', 'New one', 'Old laptop', 'Connect'])
  expect(toggle().text()).toBe('Hide revoked')
  expect(toggle().attributes('aria-expanded')).toBe('true')
  await toggle().trigger('click')
  expect(unit(w, 'Old laptop').exists()).toBe(false)
  expect(toggle().text()).toBe('Show 1 revoked')
  expect(w.text()).not.toContain('NO SECRET')
  w.unmount()
})

test.each([true, false])('Status sizes connection controls and Connect for the layout (phone: %s)', async (phone) => {
  vi.stubGlobal('matchMedia', () => ({ matches: phone, addEventListener() {}, removeEventListener() {} }))
  const { w } = await mountPanel({ '/api/inbox/connections': [conn(1)] })
  // Load shared styles first, as in the app, so the test exercises Vue's scoped selectors.
  const block = parse(panelSource).descriptor.styles[0]!
  const css = compileStyle({ filename: 'AgentsPanel.vue', source: block.content, scoped: block.scoped, id: AgentsPanel.__scopeId! })
  expect(css.errors).toEqual([])
  const style = document.createElement('style')
  style.textContent = parts + '\n' + css.code
  document.head.append(style)
  document.body.classList.add('rs')
  try {
    for (const [selector, width] of [['.ag-side', '260px'], ['.ag-form', '640px']] as const) {
      const layout = getComputedStyle(w.get(selector).element)
      expect(layout.flexBasis).toBe(phone ? 'auto' : width)
      expect(layout.flexGrow).toBe(phone ? '0' : '1')
    }
  } finally {
    document.body.classList.remove('rs')
    style.remove()
  }
})

test('without waiting proposals the Inbox lamp is dark', async () => {
  const { w } = await mountPanel({ '/api/inbox/connections': [conn(1)] })
  expect(w.find('.msgbtn').attributes('data-lit')).toBeUndefined()
  expect(w.find('.msgbtn').attributes('aria-label')).toBe('Open the Inbox')
  expect(w.find('button.ag-rev').exists()).toBe(false)
  w.unmount()
})

test('Revoke pulls the plug half out and asks, then pulls it out', async () => {
  let revoked = false
  const { w, calls } = await mountPanel({
    '/api/inbox/connections/1/revoke': () => { revoked = true; return {} },
    '/api/inbox/connections': () => [conn(1, { name: 'Claude at home', ...(revoked ? { revoked_at: at(1000), revoked_by: 'alice' } : {}) })],
  })
  const home = () => unit(w, 'Claude at home')
  await home().find('button.jackbtn').trigger('click')
  expect(home().find('[data-jack]').attributes('data-jack')).toBe('asking')
  expect(home().text()).toContain('Revoke Claude at home? Its token stops working at once.')
  await home().findAll('button').find((b) => b.text() === 'Cancel')!.trigger('click')
  expect(home().find('[data-jack]').attributes('data-jack')).toBe('in')
  expect(calls.some((c) => c.url.endsWith('/revoke'))).toBe(false)
  await home().find('button.jackbtn').trigger('click')
  await home().findAll('button.key').find((b) => b.text() === 'Revoke')!.trigger('click')
  await flushPromises()
  expect(home().find('[data-jack]').attributes('data-jack')).toBe('out')
  expect(home().find('.led').classes()).toContain('off')
  expect(home().text()).toContain('REVOKED JUST NOW')
  expect(home().find('.plate .sub').text()).toBe('Revoked by alice')
  const toggle = () => unit(w, 'Agents').find('button.ag-rev')
  expect(toggle().text()).toBe('Hide revoked')
  expect(toggle().attributes('aria-expanded')).toBe('true')
  await toggle().trigger('click')
  expect(home().exists()).toBe(false)
  expect(toggle().text()).toBe('Show 1 revoked')
  w.unmount()
})

test('revoking an active unit keeps it visible while older revoked units stay hidden', async () => {
  let revoked = false
  const { w } = await mountPanel({
    '/api/inbox/connections/1/revoke': () => { revoked = true; return {} },
    '/api/inbox/connections': () => [
      conn(1, { name: 'Claude at home', ...(revoked ? { revoked_at: at(1000), revoked_by: 'alice' } : {}) }),
      conn(2, { name: 'Old laptop', revoked_at: at(49 * hour), revoked_by: 'tikhon' }),
    ],
  })
  const toggle = () => unit(w, 'Agents').find('button.ag-rev')
  expect(unit(w, 'Old laptop').exists()).toBe(false)
  expect(toggle().text()).toBe('Show 1 revoked')
  await unit(w, 'Claude at home').find('button.jackbtn').trigger('click')
  await unit(w, 'Claude at home').findAll('button.key').find((b) => b.text() === 'Revoke')!.trigger('click')
  await flushPromises()
  expect(unit(w, 'Claude at home').find('[data-jack]').attributes('data-jack')).toBe('out')
  expect(unit(w, 'Old laptop').exists()).toBe(false)
  expect(toggle().text()).toBe('Show 1 revoked')
  await toggle().trigger('click')
  expect(unit(w, 'Old laptop').exists()).toBe(true)
  expect(toggle().text()).toBe('Hide revoked')
  await toggle().trigger('click')
  expect(unit(w, 'Claude at home').exists()).toBe(false)
  expect(unit(w, 'Old laptop').exists()).toBe(false)
  expect(toggle().text()).toBe('Show 2 revoked')
  w.unmount()
})

test('hidden revoked connections still count toward pending proposals and light the Inbox lamp', async () => {
  const { w } = await mountPanel({ '/api/inbox/connections': [
    conn(1, { name: 'Claude at home', proposals: 0 }),
    conn(2, { name: 'Old laptop', revoked_at: at(49 * hour), revoked_by: 'tikhon', proposals: 2 }),
  ] })
  expect(unit(w, 'Old laptop').exists()).toBe(false)
  expect(unit(w, 'Agents').text()).toContain('1 CONNECTED')
  expect(unit(w, 'Agents').text()).toContain('2 PROPOSALS PENDING')
  expect(w.find('.msgbtn').attributes('data-lit')).toBe('')
  expect(w.find('.msgbtn').attributes('aria-label')).toBe('Open the Inbox, proposals wait')
  w.unmount()
})

test('a failed revoke keeps the unit active and clears the pending visibility marker', async () => {
  let externallyRevoked = false
  const { w } = await mountPanel({
    '/api/inbox/connections/1/revoke': () => new Reply(500, { error: 'revoke failed' }),
    '/api/inbox/connections': () => [
      conn(1, { name: 'Claude at home', ...(externallyRevoked ? { revoked_at: at(1000), revoked_by: 'cli' } : {}) }),
      conn(2, { name: 'Old laptop', revoked_at: at(49 * hour), revoked_by: 'tikhon' }),
    ],
  })
  const toggle = () => unit(w, 'Agents').find('button.ag-rev')
  await unit(w, 'Claude at home').find('button.jackbtn').trigger('click')
  await unit(w, 'Claude at home').findAll('button.key').find((b) => b.text() === 'Revoke')!.trigger('click')
  await flushPromises()
  expect(unit(w, 'Claude at home').find('[data-jack]').attributes('data-jack')).toBe('asking')
  expect(unit(w, 'Agents').find('[role="alert"]').text()).toContain('revoke failed')
  expect(toggle().text()).toBe('Show 1 revoked')
  externallyRevoked = true
  await useAgents().loadConnections()
  await flushPromises()
  expect(unit(w, 'Claude at home').exists()).toBe(false)
  expect(toggle().text()).toBe('Show 2 revoked')
  w.unmount()
})

test('a new prompt locks the form, and Done asks when nothing was copied', async () => {
  vi.stubGlobal('navigator', { clipboard: { writeText: async () => {} } })
  const created = { connection: conn(7, { name: 'Claude on the laptop' }), token: 'shelf_agent_SECRET', prompt: 'PROMPT shelf_agent_SECRET' }
  const { w, calls } = await mountPanel({
    '/api/inbox/connections': (_u: string, init?: RequestInit) => (init?.method === 'POST' ? created : []),
  })
  const connect = unit(w, 'Connect')
  expect(connect.find('button[type="submit"]').classes()).toContain('sun')
  expect(connect.text()).not.toContain('No agent can accept')
  await connect.find('input').setValue('Claude on the laptop')
  expect(connect.find('.rocker').exists()).toBe(false)
  expect(connect.find('.ops').text()).toContain('Everything')
  await connect.findAll('button').find((b) => b.text() === 'Choose')!.trigger('click')
  await connect.findAll('.rocker')[1]!.trigger('click')
  expect(connect.find('.ops').text()).toContain('1 of 2')
  await connect.find('form').trigger('submit')
  await flushPromises()
  const post = calls.find((c) => c.init?.method === 'POST')!
  expect(JSON.parse(post.init!.body as string)).toEqual({ name: 'Claude on the laptop', operations: ['library.read'] })

  expect(w.text()).toContain('Prompt for Claude on the laptop')
  expect(w.find('input').attributes('readonly')).toBeDefined()
  expect(w.findAll('.rocker').every((r) => r.attributes('aria-disabled') === 'true')).toBe(true)
  await w.findAll('.rocker')[1]!.trigger('click')
  expect(w.findAll('.rocker')[1]!.attributes('aria-checked')).toBe('false')
  const submit = w.find('button[type="submit"]')
  expect(submit.attributes('disabled')).toBeDefined()
  expect(submit.classes()).not.toContain('sun')
  expect(w.findAll('.key.sun').map((b) => b.text())).toEqual(['Copy prompt'])

  const button = (text: string) => w.findAll('button').find((b) => b.text() === text)
  await button('Done')!.trigger('click')
  expect(w.text()).toContain('Nothing copied yet, and Shelf shows it only once.')
  expect(w.text()).toContain('shelf_agent_SECRET')
  await button('Copy prompt')!.trigger('click')
  await flushPromises()
  expect(w.text()).toContain('Prompt copied.')
  expect(w.text()).not.toContain('Nothing copied yet')
  await button('Done')!.trigger('click')
  expect(w.text()).not.toContain('shelf_agent_SECRET')
  expect(w.find('input').attributes('readonly')).toBeUndefined()
  expect((w.find('input').element as HTMLInputElement).value).toBe('')
  expect(w.find('.rocker').exists()).toBe(false)
  expect(w.find('.ops').text()).toContain('Everything')
  w.unmount()
})

test('Close anyway drops the prompt without a copy', async () => {
  const created = { connection: conn(7), token: 'shelf_agent_SECRET', prompt: 'PROMPT' }
  const { w } = await mountPanel({ '/api/inbox/connections': (_u: string, init?: RequestInit) => (init?.method === 'POST' ? created : []) })
  await w.find('input').setValue('Agent 7')
  await w.find('form').trigger('submit')
  await flushPromises()
  await w.findAll('button').find((b) => b.text() === 'Done')!.trigger('click')
  await w.findAll('button').find((b) => b.text() === 'Close anyway')!.trigger('click')
  expect(w.text()).not.toContain('shelf_agent_SECRET')
  w.unmount()
})

test('without Shelf sign-in Connect names the CLI command', async () => {
  const { w } = await mountPanel({ '/api/inbox': { ...info, accounts: 'none', can_create_connections: false }, '/api/inbox/connections': [] })
  expect(unit(w, 'Connect').text()).toContain('shelf manage agents add <name>')
  expect(unit(w, 'Connect').find('form').exists()).toBe(false)
  w.unmount()
})

test('with the rockers closed, Connect allows every operation', async () => {
  const created = { connection: conn(7), token: 'shelf_agent_SECRET', prompt: 'PROMPT' }
  const { w, calls } = await mountPanel({ '/api/inbox/connections': (_u: string, init?: RequestInit) => (init?.method === 'POST' ? created : []) })
  await w.find('input').setValue('Agent 7')
  await w.find('form').trigger('submit')
  await flushPromises()
  const post = calls.find((c) => c.init?.method === 'POST')!
  expect(JSON.parse(post.init!.body as string)).toEqual({ name: 'Agent 7', operations: ['library.read', 'covers.upload'] })
  w.unmount()
})

test('New secret asks, then shows the prompt in its unit and leaves Connect open', async () => {
  const renewed = { connection: conn(1, { name: 'Claude at home' }), token: 'shelf_agent_NEW', prompt: 'PROMPT shelf_agent_NEW' }
  const { w, calls } = await mountPanel({
    '/api/inbox/connections/1/secret': renewed,
    '/api/inbox/connections': [conn(1, { name: 'Claude at home' }), conn(2, { name: 'Old laptop', revoked_at: at(hour) })],
  })
  const home = () => unit(w, 'Claude at home')
  const button = (text: string) => home().findAll('button').find((b) => b.text() === text)
  await unit(w, 'Agents').find('button.ag-rev').trigger('click')
  expect(unit(w, 'Old laptop').findAll('button').some((b) => b.text() === 'New secret')).toBe(false)
  await button('New secret')!.trigger('click')
  expect(home().text()).toContain('Give Claude at home a new secret? The old one stops working at once.')
  await button('Cancel')!.trigger('click')
  expect(calls.some((c) => c.url.endsWith('/secret'))).toBe(false)
  await button('New secret')!.trigger('click')
  await home().findAll('button.key.sun').find((b) => b.text() === 'New secret')!.trigger('click')
  await flushPromises()
  expect(calls.find((c) => c.url.endsWith('/secret'))!.init?.method).toBe('POST')
  expect(home().text()).toContain('shelf_agent_NEW')
  expect(home().text()).toContain('The old secret no longer works.')
  expect(button('New secret')).toBeUndefined()
  expect(unit(w, 'Connect').text()).not.toContain('shelf_agent_NEW')
  expect(unit(w, 'Connect').find('input').attributes('readonly')).toBeUndefined()
  await button('Done')!.trigger('click')
  await button('Close anyway')!.trigger('click')
  expect(w.text()).not.toContain('shelf_agent_NEW')
  expect(button('New secret')).toBeDefined()
  w.unmount()
})

test('without Shelf sign-in no unit offers a new secret', async () => {
  const { w } = await mountPanel({ '/api/inbox': { ...info, accounts: 'none', can_create_connections: false }, '/api/inbox/connections': [conn(1)] })
  expect(w.findAll('button').some((b) => b.text() === 'New secret')).toBe(false)
  w.unmount()
})
