import { flushPromises, mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import App from '../src/App.vue'
import router from '../src/router'

vi.mock('../src/api/client', () => ({
  getClientV2: async (key: string) => ({ key, clientID: key, online: true }),
}))

vi.mock('../src/api/proxy', () => ({
  getProxyByNameV2: async (name: string) => ({
    name,
    type: 'tcp',
    status: 'online',
    todayTrafficIn: 0,
    todayTrafficOut: 0,
  }),
  getProxyTraffic: async () => ({ history: [] }),
  getProxiesV2: async () => ({ items: [], total: 0, page: 1, pageSize: 20 }),
}))

vi.mock('../src/api/server', () => ({
  getServerInfo: async () => ({ config: {} }),
}))

describe('detail navigation', () => {
  it.each(['/clients', '/proxy'])(
    'loads the new record when navigating within %s',
    async (path) => {
      vi.stubGlobal('scrollTo', vi.fn())
      await router.push(`${path}/alpha`)
      const wrapper = mount(App, { global: { plugins: [router] } })
      await flushPromises()
      expect(wrapper.get('h1').text()).toBe('alpha')

      await router.push(`${path}/beta`)
      await flushPromises()
      expect(wrapper.get('h1').text()).toBe('beta')
    },
  )
})
