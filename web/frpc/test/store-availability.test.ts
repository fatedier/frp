import { defineComponent } from 'vue'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import { ElMessage } from 'element-plus'
import { HTTPError } from '../src/api/http'
import { useProxyStore } from '../src/stores/proxy'
import { useVisitorStore } from '../src/stores/visitor'
import { useStoreAvailabilityStore } from '../src/stores/store-availability'
import { guardStoreRoute } from '../src/router'
import VisitorList from '../src/views/VisitorList.vue'

function jsonResponse(status: number, body: unknown, statusText = 'OK') {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { 'Content-Type': 'application/json' },
  })
}

describe('unified store availability and router guard', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('shares storeEnabled and storeChecked across proxy and visitor stores on 404 and 200', async () => {
    const proxyStore = useProxyStore()
    const visitorStore = useVisitorStore()
    const availability = useStoreAvailabilityStore()

    const fetchMock = vi.fn(async () =>
      jsonResponse(
        404,
        { Code: 404, Msg: 'store API is disabled' },
        'Not Found',
      ),
    )
    vi.stubGlobal('fetch', fetchMock)

    await proxyStore.fetchStoreProxies()

    expect(availability.storeChecked).toBe(true)
    expect(availability.storeEnabled).toBe(false)
    expect(proxyStore.storeChecked).toBe(true)
    expect(proxyStore.storeEnabled).toBe(false)
    expect(visitorStore.storeChecked).toBe(true)
    expect(visitorStore.storeEnabled).toBe(false)

    // Since storeChecked is true, visitorStore.checkStoreEnabled reuses shared state
    expect(await visitorStore.checkStoreEnabled()).toBe(false)
    expect(fetchMock).toHaveBeenCalledTimes(1)

    // Explicit refresh when store becomes enabled updates both stores
    fetchMock.mockResolvedValueOnce(jsonResponse(200, { visitors: [] }))
    await visitorStore.fetchStoreVisitors()

    expect(visitorStore.storeEnabled).toBe(true)
    expect(proxyStore.storeEnabled).toBe(true)
    expect(await proxyStore.checkStoreEnabled()).toBe(true)
  })

  it('rethrows non-404 errors without marking store disabled or locking storeChecked', async () => {
    const proxyStore = useProxyStore()
    const visitorStore = useVisitorStore()

    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          500,
          { Code: 500, Msg: 'disk read error' },
          'Internal Server Error',
        ),
      )
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockResolvedValueOnce(jsonResponse(200, { proxies: [] }))
    vi.stubGlobal('fetch', fetchMock)

    await expect(proxyStore.fetchStoreProxies()).rejects.toMatchObject({
      status: 500,
      message: 'disk read error',
    })
    expect(proxyStore.storeChecked).toBe(false)
    expect(proxyStore.storeEnabled).toBe(false)
    expect(visitorStore.storeChecked).toBe(false)

    await expect(visitorStore.fetchStoreVisitors()).rejects.toThrow(
      'Failed to fetch',
    )
    expect(visitorStore.storeChecked).toBe(false)
    expect(visitorStore.storeEnabled).toBe(false)

    // Subsequent check retries because storeChecked was not locked to true
    expect(await proxyStore.checkStoreEnabled()).toBe(true)
    expect(proxyStore.storeChecked).toBe(true)
    expect(visitorStore.storeEnabled).toBe(true)

    // Transient 401 after store was already enabled must not flip storeEnabled to false
    fetchMock.mockResolvedValueOnce(
      jsonResponse(401, { Code: 401, Msg: 'auth required' }, 'Unauthorized'),
    )
    await expect(proxyStore.fetchStoreProxies()).rejects.toBeInstanceOf(
      HTTPError,
    )
    expect(proxyStore.storeEnabled).toBe(true)
    expect(visitorStore.storeEnabled).toBe(true)
  })

  it('checks visitor store for visitor routes and proxy store for proxy routes in router guard', async () => {
    const Dummy = defineComponent({ template: '<div />' })
    const testRouter = createRouter({
      history: createMemoryHistory(),
      routes: [
        { path: '/proxies', name: 'ProxyList', component: Dummy },
        {
          path: '/proxies/create',
          name: 'ProxyCreate',
          component: Dummy,
          meta: { requiresStore: 'proxy' },
        },
        { path: '/visitors', name: 'VisitorList', component: Dummy },
        {
          path: '/visitors/create',
          name: 'VisitorCreate',
          component: Dummy,
          meta: { requiresStore: 'visitor' },
        },
      ],
    })
    testRouter.beforeEach(guardStoreRoute)

    const errorSpy = vi
      .spyOn(ElMessage, 'error')
      .mockImplementation(() => ({ close: () => {} }) as any)
    const warningSpy = vi
      .spyOn(ElMessage, 'warning')
      .mockImplementation(() => ({ close: () => {} }) as any)

    const fetchMock = vi.fn(async (url: string) => {
      if (url === '/api/store/visitors') {
        return jsonResponse(
          500,
          { Code: 500, Msg: 'visitor store unavailable' },
          'Internal Server Error',
        )
      }
      throw new Error(`Unexpected URL: ${url}`)
    })
    vi.stubGlobal('fetch', fetchMock)

    await testRouter.push('/visitors/create')

    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock.mock.calls[0][0]).toBe('/api/store/visitors')
    expect(errorSpy).toHaveBeenCalledWith(
      'Failed to check store status: visitor store unavailable',
    )
    expect(warningSpy).not.toHaveBeenCalled()
    expect(testRouter.currentRoute.value.name).toBe('VisitorList')

    // Because 500 did not lock storeChecked, navigating to /proxies/create now checks proxy store
    fetchMock.mockImplementationOnce(async (url: string) => {
      expect(url).toBe('/api/store/proxies')
      return jsonResponse(404, { Code: 404, Msg: 'disabled' }, 'Not Found')
    })

    await testRouter.push('/proxies/create')

    expect(warningSpy).toHaveBeenCalledTimes(1)
    expect(testRouter.currentRoute.value.name).toBe('ProxyList')
  })

  it('surfaces non-404 errors via ElMessage.error in VisitorList without marking store disabled', async () => {
    const errorSpy = vi
      .spyOn(ElMessage, 'error')
      .mockImplementation(() => ({ close: () => {} }) as any)

    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          500,
          { Code: 500, Msg: 'backend failure' },
          'Internal Server Error',
        ),
      ),
    )

    const visitorRouter = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/visitors', component: VisitorList }],
    })
    visitorRouter.push('/visitors')
    await visitorRouter.isReady()

    const wrapper = mount(VisitorList, {
      global: {
        plugins: [visitorRouter],
        directives: { loading: () => {} },
        stubs: {
          'el-icon': defineComponent({ template: '<span><slot /></span>' }),
          'el-input': defineComponent({ template: '<input />' }),
          ActionButton: defineComponent({
            template: '<button><slot /></button>',
          }),
          FilterDropdown: defineComponent({ template: '<div />' }),
          PopoverMenu: defineComponent({ template: '<div><slot /></div>' }),
          PopoverMenuItem: defineComponent({ template: '<div><slot /></div>' }),
          ConfirmDialog: defineComponent({ template: '<div />' }),
        },
      },
    })

    await flushPromises()

    expect(errorSpy).toHaveBeenCalledWith(
      'Failed to load store visitors: backend failure',
    )
    expect(wrapper.find('.store-disabled').exists()).toBe(false)
  })
})
