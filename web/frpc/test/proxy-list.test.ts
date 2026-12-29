import { defineComponent } from 'vue'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import { ElMessage } from 'element-plus'
import { useProxyStore } from '../src/stores/proxy'
import ProxyList from '../src/views/ProxyList.vue'

function jsonResponse(status: number, body: unknown, statusText = 'OK') {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { 'Content-Type': 'application/json' },
  })
}

const commonStubs = {
  'el-icon': defineComponent({ template: '<span><slot /></span>' }),
  'el-input': defineComponent({
    props: ['modelValue'],
    emits: ['update:modelValue'],
    template:
      '<input :value="modelValue" @input="$emit(\'update:modelValue\', $event.target.value)" />',
  }),
  ActionButton: defineComponent({
    emits: ['click'],
    template:
      '<button class="action-btn" @click="$emit(\'click\')"><slot /></button>',
  }),
  FilterDropdown: defineComponent({ template: '<div />' }),
  ConfirmDialog: defineComponent({ template: '<div />' }),
  PopoverMenu: defineComponent({ template: '<div><slot /></div>' }),
  PopoverMenuItem: defineComponent({ template: '<div><slot /></div>' }),
}

function makeRouter(initialUrl: string) {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/proxies', name: 'ProxyList', component: ProxyList },
      {
        path: '/proxies/detail/:name',
        name: 'ProxyDetail',
        component: defineComponent({ template: '<div />' }),
      },
    ],
  })
  router.push(initialUrl)
  return router
}

describe('ProxyList lazy store loading and status filtering', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('only calls fetchStatus on status tab mount and refresh, then loads store on tab switch', async () => {
    const calls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        calls.push(url)
        if (url === '/api/status') {
          return jsonResponse(200, {
            tcp: [
              {
                name: 'p-run',
                type: 'tcp',
                status: 'running',
                err: '',
                local_addr: '127.0.0.1:22',
                plugin: '',
                remote_addr: ':6000',
              },
              {
                name: 'p-err',
                type: 'tcp',
                status: 'check failed',
                err: 'dial error',
                local_addr: '127.0.0.1:80',
                plugin: '',
                remote_addr: ':6001',
              },
              {
                name: 'p-wait',
                type: 'tcp',
                status: 'wait start',
                err: '',
                local_addr: '127.0.0.1:81',
                plugin: '',
                remote_addr: '',
              },
              {
                name: 'p-closed',
                type: 'tcp',
                status: 'closed',
                err: '',
                local_addr: '127.0.0.1:82',
                plugin: '',
                remote_addr: '',
              },
            ],
          })
        }
        if (url === '/api/store/proxies') {
          return jsonResponse(200, {
            proxies: [
              { name: 'store-p1', type: 'tcp', tcp: { localPort: 9000 } },
            ],
          })
        }
        throw new Error(`Unexpected URL: ${url}`)
      }),
    )

    const router = makeRouter('/proxies')
    await router.isReady()

    const wrapper = mount(ProxyList, {
      global: {
        plugins: [router],
        directives: { loading: () => {} },
        stubs: commonStubs,
      },
    })
    await flushPromises()

    expect(calls).toEqual(['/api/status'])

    // Normalized status group filtering via StatusPills
    const pills = wrapper.findAll('button.pill')
    expect(pills.map((p) => p.text())).toEqual([
      'All 4',
      'Running 1',
      'Error 1',
      'Waiting 1',
      'Closed 1',
    ])

    await pills[2].trigger('click') // Error
    expect(wrapper.findAll('.proxy-name').map((n) => n.text())).toEqual([
      'p-err',
    ])

    await pills[3].trigger('click') // Waiting
    expect(wrapper.findAll('.proxy-name').map((n) => n.text())).toEqual([
      'p-wait',
    ])

    await pills[4].trigger('click') // Closed
    expect(wrapper.findAll('.proxy-name').map((n) => n.text())).toEqual([
      'p-closed',
    ])

    // Refresh on status tab still must not fetch store proxies
    await wrapper.find('.tab-actions .action-btn').trigger('click')
    await flushPromises()
    expect(calls).toEqual(['/api/status', '/api/status'])

    // Switch to Store tab fetches store proxies once
    const tabBtns = wrapper.findAll('.tab-btn')
    await tabBtns[1].trigger('click')
    await flushPromises()

    expect(calls).toEqual(['/api/status', '/api/status', '/api/store/proxies'])

    // Refresh on Store tab fetches both status and store proxies
    await wrapper.find('.tab-actions .action-btn').trigger('click')
    await flushPromises()

    expect(calls).toEqual([
      '/api/status',
      '/api/status',
      '/api/store/proxies',
      '/api/status',
      '/api/store/proxies',
    ])
  })

  it('fetches store proxies once without double-fetching on direct ?tab=store load and surfaces 500 errors', async () => {
    const errorSpy = vi
      .spyOn(ElMessage, 'error')
      .mockImplementation(() => ({ close: () => {} }) as any)

    const calls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        calls.push(url)
        if (url === '/api/status') {
          return jsonResponse(200, {})
        }
        if (url === '/api/store/proxies') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'store read failed' },
            'Internal Server Error',
          )
        }
        throw new Error(`Unexpected URL: ${url}`)
      }),
    )

    const router = makeRouter('/proxies?tab=store')
    await router.isReady()

    const wrapper = mount(ProxyList, {
      global: {
        plugins: [router],
        directives: { loading: () => {} },
        stubs: commonStubs,
      },
    })
    await flushPromises()

    expect(calls.filter((u) => u === '/api/status')).toHaveLength(1)
    expect(calls.filter((u) => u === '/api/store/proxies')).toHaveLength(1)
    expect(errorSpy).toHaveBeenCalledWith(
      'Failed to load store proxies: store read failed',
    )
    expect(wrapper.find('.store-disabled').exists()).toBe(false)

    // Succeeding fetchStatus must not clear storeError shown on Store tab
    const proxyStore = useProxyStore()
    await proxyStore.fetchStatus()
    await flushPromises()
    expect(proxyStore.storeError).toBe('store read failed')
    expect(wrapper.find('.empty-hint').text()).toBe('store read failed')
  })
})
