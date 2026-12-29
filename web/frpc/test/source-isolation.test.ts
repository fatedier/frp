import { defineComponent } from 'vue'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import { useProxyStore } from '../src/stores/proxy'
import ProxyDetail from '../src/views/ProxyDetail.vue'
import VisitorDetail from '../src/views/VisitorDetail.vue'
import type { ProxyDefinition } from '../src/types'

function jsonResponse(status: number, body: unknown, statusText = 'OK') {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { 'Content-Type': 'application/json' },
  })
}

const detailStubs = {
  'el-icon': defineComponent({ template: '<span><slot /></span>' }),
  ActionButton: defineComponent({
    emits: ['click'],
    template:
      '<button class="action-btn" @click="$emit(\'click\')"><slot /></button>',
  }),
  ProxyFormLayout: defineComponent({
    props: ['modelValue'],
    template:
      '<div class="proxy-form-stub" :data-port="modelValue?.localPort" />',
  }),
  VisitorFormLayout: defineComponent({
    props: ['modelValue'],
    template:
      '<div class="visitor-form-stub" :data-port="modelValue?.bindPort" />',
  }),
}

describe('storeProxyWithStatus runtime config isolation', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('does not borrow same-name running config proxy state onto disabled or non-store cards', () => {
    const proxyStore = useProxyStore()
    proxyStore.proxies = [
      {
        name: 'ssh',
        type: 'tcp',
        status: 'running',
        err: 'config error should not leak',
        local_addr: '127.0.0.1:22',
        plugin: 'unix_domain_socket',
        remote_addr: '198.51.100.1:6000',
        // omitted source means config proxy
      },
    ]

    const disabledStoreDef: ProxyDefinition = {
      name: 'ssh',
      type: 'tcp',
      tcp: {
        enabled: false,
        localIP: '10.0.0.2',
        localPort: 2222,
        remotePort: 7000,
      },
    }

    expect(proxyStore.storeProxyWithStatus(disabledStoreDef)).toEqual({
      name: 'ssh',
      type: 'tcp',
      status: 'disabled',
      err: '',
      local_addr: '10.0.0.2:2222',
      remote_addr: ':7000',
      plugin: '',
      source: 'store',
    })

    const enabledStoreDef: ProxyDefinition = {
      name: 'ssh',
      type: 'tcp',
      tcp: {
        enabled: true,
        localIP: '10.0.0.2',
        localPort: 2222,
        remotePort: 7000,
      },
    }

    // Runtime proxy has source !== 'store', so it still must not be merged
    expect(proxyStore.storeProxyWithStatus(enabledStoreDef)).toEqual({
      name: 'ssh',
      type: 'tcp',
      status: 'waiting',
      err: '',
      local_addr: '10.0.0.2:2222',
      remote_addr: ':7000',
      plugin: '',
      source: 'store',
    })
  })

  it('merges runtime status only when enabled is true and runtime proxy has source === "store"', () => {
    const proxyStore = useProxyStore()
    proxyStore.proxies = [
      {
        name: 'web',
        type: 'tcp',
        status: 'running',
        err: '',
        local_addr: '127.0.0.1:8080',
        plugin: '',
        remote_addr: '203.0.113.10:8080',
        source: 'store',
      },
    ]

    const storeDef: ProxyDefinition = {
      name: 'web',
      type: 'tcp',
      tcp: {
        enabled: true,
        localPort: 8080,
        remotePort: 8080,
      },
    }

    expect(proxyStore.storeProxyWithStatus(storeDef)).toEqual({
      name: 'web',
      type: 'tcp',
      status: 'running',
      err: '',
      local_addr: '127.0.0.1:8080',
      remote_addr: '203.0.113.10:8080',
      plugin: '',
      source: 'store',
    })
  })
})

describe('ProxyDetail and VisitorDetail source isolation', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('keeps running config proxy labeled config without Edit or ?tab=store even when same-name store proxy exists', async () => {
    const proxyStore = useProxyStore()
    proxyStore.storeProxies = [
      { name: 'ssh', type: 'tcp', tcp: { enabled: false, localPort: 2222 } },
    ]

    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url === '/api/status') {
          return jsonResponse(200, {
            tcp: [
              {
                name: 'ssh',
                type: 'tcp',
                status: 'check failed',
                err: 'health check failed',
                local_addr: '127.0.0.1:22',
                plugin: '',
                remote_addr: ':6000',
              },
            ],
          })
        }
        if (url === '/api/proxy/ssh/config') {
          return jsonResponse(200, {
            name: 'ssh',
            type: 'tcp',
            tcp: { localPort: 22, remotePort: 6000 },
          })
        }
        if (url === '/api/store/proxies/ssh') {
          return jsonResponse(200, {
            name: 'ssh',
            type: 'tcp',
            tcp: { enabled: false, localPort: 2222, remotePort: 7000 },
          })
        }
        throw new Error(`Unexpected URL: ${url}`)
      }),
    )

    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        {
          path: '/proxies',
          component: defineComponent({ template: '<div />' }),
        },
        { path: '/proxies/detail/:name', component: ProxyDetail },
      ],
    })
    router.push('/proxies/detail/ssh')
    await router.isReady()

    const wrapper = mount(ProxyDetail, {
      global: {
        plugins: [router],
        directives: { loading: () => {} },
        stubs: detailStubs,
      },
    })
    await flushPromises()

    expect(wrapper.find('.header-subtitle').text()).toContain('Source: config')
    expect(wrapper.find('.breadcrumb-link').attributes('href')).toBe('/proxies')
    expect(wrapper.find('.header-actions').exists()).toBe(false)
    expect(wrapper.find('.status-pill').text()).toBe('check failed')
    expect(wrapper.find('.status-pill').classes()).toContain('error')
    expect(wrapper.find('.proxy-form-stub').attributes('data-port')).toBe('22')
  })

  it('marks disabled store proxy as store via getStoreProxy when not found in runtime status', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url === '/api/status') {
          return jsonResponse(200, {})
        }
        if (url === '/api/proxy/db/config') {
          return jsonResponse(200, {
            name: 'db',
            type: 'tcp',
            tcp: { enabled: false, localPort: 5432 },
          })
        }
        if (url === '/api/store/proxies/db') {
          return jsonResponse(200, {
            name: 'db',
            type: 'tcp',
            tcp: { enabled: false, localPort: 5432 },
          })
        }
        throw new Error(`Unexpected URL: ${url}`)
      }),
    )

    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        {
          path: '/proxies',
          component: defineComponent({ template: '<div />' }),
        },
        { path: '/proxies/detail/:name', component: ProxyDetail },
      ],
    })
    router.push('/proxies/detail/db')
    await router.isReady()

    const wrapper = mount(ProxyDetail, {
      global: {
        plugins: [router],
        directives: { loading: () => {} },
        stubs: detailStubs,
      },
    })
    await flushPromises()

    expect(wrapper.find('.header-subtitle').text()).toContain('Source: store')
    expect(wrapper.find('.breadcrumb-link').attributes('href')).toBe(
      '/proxies?tab=store',
    )
    expect(wrapper.find('.header-actions').exists()).toBe(true)
    expect(wrapper.find('.status-pill').text()).toBe('disabled')
    expect(wrapper.find('.status-pill').classes()).toContain('disabled')
  })

  it('treats 404 from getStoreProxy as config when proxy is not in runtime status', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url === '/api/status') {
          return jsonResponse(200, {})
        }
        if (url === '/api/proxy/cfg-only/config') {
          return jsonResponse(200, {
            name: 'cfg-only',
            type: 'tcp',
            tcp: { localPort: 3306 },
          })
        }
        if (url === '/api/store/proxies/cfg-only') {
          return jsonResponse(404, { Code: 404, Msg: 'not found' }, 'Not Found')
        }
        throw new Error(`Unexpected URL: ${url}`)
      }),
    )

    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        {
          path: '/proxies',
          component: defineComponent({ template: '<div />' }),
        },
        { path: '/proxies/detail/:name', component: ProxyDetail },
      ],
    })
    router.push('/proxies/detail/cfg-only')
    await router.isReady()

    const wrapper = mount(ProxyDetail, {
      global: {
        plugins: [router],
        directives: { loading: () => {} },
        stubs: detailStubs,
      },
    })
    await flushPromises()

    expect(wrapper.find('.header-subtitle').text()).toContain('Source: config')
    expect(wrapper.find('.breadcrumb-link').attributes('href')).toBe('/proxies')
    expect(wrapper.find('.header-actions').exists()).toBe(false)
  })

  it('marks running store proxy as store with Edit and ?tab=store breadcrumb', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url === '/api/status') {
          return jsonResponse(200, {
            tcp: [
              {
                name: 'store-live',
                type: 'tcp',
                status: 'running',
                err: '',
                local_addr: '127.0.0.1:9000',
                plugin: '',
                remote_addr: ':9000',
                source: 'store',
              },
            ],
          })
        }
        if (url === '/api/proxy/store-live/config') {
          return jsonResponse(200, {
            name: 'store-live',
            type: 'tcp',
            tcp: { localPort: 9000 },
          })
        }
        throw new Error(`Unexpected URL: ${url}`)
      }),
    )

    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        {
          path: '/proxies',
          component: defineComponent({ template: '<div />' }),
        },
        { path: '/proxies/detail/:name', component: ProxyDetail },
      ],
    })
    router.push('/proxies/detail/store-live')
    await router.isReady()

    const wrapper = mount(ProxyDetail, {
      global: {
        plugins: [router],
        directives: { loading: () => {} },
        stubs: detailStubs,
      },
    })
    await flushPromises()

    expect(wrapper.find('.header-subtitle').text()).toContain('Source: store')
    expect(wrapper.find('.breadcrumb-link').attributes('href')).toBe(
      '/proxies?tab=store',
    )
    expect(wrapper.find('.header-actions').exists()).toBe(true)
  })

  it('keeps active config visitor labeled config without Edit when same-name store visitor is disabled', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url === '/api/visitor/v1/config') {
          return jsonResponse(200, {
            name: 'v1',
            type: 'stcp',
            stcp: { serverName: 'active-cfg', bindPort: 6000 },
          })
        }
        if (url === '/api/store/visitors/v1') {
          return jsonResponse(200, {
            name: 'v1',
            type: 'stcp',
            stcp: {
              enabled: false,
              serverName: 'disabled-store',
              bindPort: 7000,
            },
          })
        }
        throw new Error(`Unexpected URL: ${url}`)
      }),
    )

    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        {
          path: '/visitors',
          component: defineComponent({ template: '<div />' }),
        },
        { path: '/visitors/detail/:name', component: VisitorDetail },
      ],
    })
    router.push('/visitors/detail/v1')
    await router.isReady()

    const wrapper = mount(VisitorDetail, {
      global: {
        plugins: [router],
        directives: { loading: () => {} },
        stubs: detailStubs,
      },
    })
    await flushPromises()

    expect(wrapper.find('.header-subtitle').text()).toContain('Source: config')
    expect(wrapper.find('.header-actions').exists()).toBe(false)
    expect(wrapper.find('.visitor-form-stub').attributes('data-port')).toBe(
      '6000',
    )
  })
})
