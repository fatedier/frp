import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import { describe, expect, it, vi } from 'vitest'
import ProxyCard from '../src/components/ProxyCard.vue'
import { TCPProxy } from '../src/utils/proxy'
import ProxyDetail from '../src/views/ProxyDetail.vue'

const name = 'folder/ssh?x#y'
const clientID = 'client/a?b#c'
const key = `url.${clientID}`

vi.mock('../src/api/proxy', () => ({
  getProxyByNameV2: async () => ({ name, type: 'tcp', user: 'url', clientID }),
}))
vi.mock('../src/api/server', () => ({
  getServerInfo: async () => ({ config: {} }),
}))

function makeRouter() {
  return createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/clients', component: {} },
      { path: '/clients/:key', name: 'ClientDetail', component: {} },
      { path: '/proxies', component: {} },
      { path: '/proxy/:name', name: 'ProxyDetail', component: ProxyDetail },
    ],
  })
}

describe('Proxy detail links', () => {
  it.each([true, false])(
    'preserves the proxy name in the card link (from client: %s)',
    async (fromClient) => {
      const router = makeRouter()
      await router.push(
        fromClient ? { name: 'ClientDetail', params: { key } } : '/proxies',
      )
      const wrapper = mount(ProxyCard, {
        props: { proxy: new TCPProxy({ name }) },
        global: { plugins: [router] },
      })

      const target = router.resolve(wrapper.get('a').attributes('href'))
      expect(target.name).toBe('ProxyDetail')
      expect(target.params.name).toBe(name)
      expect(target.query).toEqual(
        fromClient ? { from: 'client', client: key } : {},
      )
    },
  )

  it.each([true, false])(
    'links back to the client (from client: %s)',
    async (fromClient) => {
      const router = makeRouter()
      await router.push({
        name: 'ProxyDetail',
        params: { name },
        query: fromClient ? { from: 'client', client: key } : {},
      })
      const wrapper = mount(ProxyDetail, {
        global: { plugins: [router], stubs: { Traffic: true } },
      })
      await flushPromises()

      const link = wrapper.get('a.breadcrumb-item:last-of-type')
      const target = router.resolve(link.attributes('href'))
      expect(target.name).toBe('ClientDetail')
      expect(target.params.key).toBe(key)
    },
  )
})
