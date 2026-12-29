import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { useProxyStore } from '../src/stores/proxy'
import { useVisitorStore } from '../src/stores/visitor'
import type { ProxyDefinition, VisitorDefinition } from '../src/types'

function jsonResponse(status: number, body: unknown, statusText = 'OK') {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { 'Content-Type': 'application/json' },
  })
}

const sampleProxy: ProxyDefinition = {
  name: 'ssh',
  type: 'tcp',
  tcp: {
    localIP: '127.0.0.1',
    localPort: 22,
    remotePort: 6000,
  },
}

const sampleVisitor: VisitorDefinition = {
  name: 'vis-ssh',
  type: 'stcp',
  stcp: {
    serverName: 'ssh-server',
    bindPort: 7001,
  },
}

describe('proxy store mutations decoupled from post-write refresh', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('resolves createProxy, updateProxy, and deleteProxy when follow-up GET fails', async () => {
    const proxyStore = useProxyStore()

    // createProxy: POST succeeds, GET /api/store/proxies fails with 500
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/proxies' && init?.method === 'POST') {
          return jsonResponse(200, sampleProxy)
        }
        if (url === '/api/store/proxies' && init?.method === 'GET') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'post-create list error' },
            'Internal Server Error',
          )
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(proxyStore.createProxy(sampleProxy)).resolves.toBeUndefined()
    expect(proxyStore.storeError).toBe('post-create list error')

    // updateProxy: PUT succeeds, GET /api/store/proxies fails with network error
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/proxies/ssh' && init?.method === 'PUT') {
          return jsonResponse(200, sampleProxy)
        }
        if (url === '/api/store/proxies' && init?.method === 'GET') {
          throw new TypeError('Failed to fetch')
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(
      proxyStore.updateProxy('ssh', sampleProxy),
    ).resolves.toBeUndefined()
    expect(proxyStore.storeError).toBe('Failed to fetch')

    // deleteProxy: DELETE succeeds, GET /api/store/proxies fails with 500
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/proxies/ssh' && init?.method === 'DELETE') {
          return new Response('', { status: 200 })
        }
        if (url === '/api/store/proxies' && init?.method === 'GET') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'post-delete list error' },
            'Internal Server Error',
          )
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(proxyStore.deleteProxy('ssh')).resolves.toBeUndefined()
    expect(proxyStore.storeError).toBe('post-delete list error')
  })

  it('resolves toggleProxy when status refresh or store list refresh fails independently', async () => {
    const proxyStore = useProxyStore()

    // Case 1: fetchStatus fails with 500, fetchStoreProxies still runs and succeeds
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/proxies/ssh' && init?.method === 'GET') {
          return jsonResponse(200, sampleProxy)
        }
        if (url === '/api/store/proxies/ssh' && init?.method === 'PUT') {
          return jsonResponse(200, {
            ...sampleProxy,
            tcp: { ...sampleProxy.tcp, enabled: false },
          })
        }
        if (url === '/api/status') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'status refresh failed' },
            'Internal Server Error',
          )
        }
        if (url === '/api/store/proxies' && init?.method === 'GET') {
          return jsonResponse(200, {
            proxies: [
              {
                ...sampleProxy,
                tcp: { ...sampleProxy.tcp, enabled: false },
              },
            ],
          })
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(proxyStore.toggleProxy('ssh', false)).resolves.toBeUndefined()
    expect(proxyStore.error).toBe('status refresh failed')
    expect(proxyStore.storeError).toBeNull()
    expect(proxyStore.storeProxies).toHaveLength(1)
    expect(proxyStore.storeProxies[0].tcp?.enabled).toBe(false)

    // Case 2: fetchStatus succeeds, fetchStoreProxies fails with network error
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/proxies/ssh' && init?.method === 'GET') {
          return jsonResponse(200, {
            ...sampleProxy,
            tcp: { ...sampleProxy.tcp, enabled: false },
          })
        }
        if (url === '/api/store/proxies/ssh' && init?.method === 'PUT') {
          return jsonResponse(200, {
            ...sampleProxy,
            tcp: { ...sampleProxy.tcp, enabled: true },
          })
        }
        if (url === '/api/status') {
          return jsonResponse(200, {
            tcp: [
              {
                name: 'ssh',
                type: 'tcp',
                status: 'running',
                err: '',
                local_addr: '127.0.0.1:22',
                plugin: '',
                remote_addr: ':6000',
                source: 'store',
              },
            ],
          })
        }
        if (url === '/api/store/proxies' && init?.method === 'GET') {
          throw new TypeError('Network disconnected')
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(proxyStore.toggleProxy('ssh', true)).resolves.toBeUndefined()
    expect(proxyStore.error).toBeNull()
    expect(proxyStore.proxies).toHaveLength(1)
    expect(proxyStore.storeError).toBe('Network disconnected')
  })

  it('still rejects proxy write failures and direct fetchStatus/fetchStoreProxies errors', async () => {
    const proxyStore = useProxyStore()

    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/proxies' && init?.method === 'POST') {
          return jsonResponse(
            409,
            { Code: 409, Msg: 'proxy already exists' },
            'Conflict',
          )
        }
        if (url === '/api/store/proxies/ssh' && init?.method === 'PUT') {
          return jsonResponse(
            400,
            { Code: 400, Msg: 'invalid port' },
            'Bad Request',
          )
        }
        if (url === '/api/store/proxies/ssh' && init?.method === 'DELETE') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'delete write failed' },
            'Internal Server Error',
          )
        }
        if (url === '/api/store/proxies/ssh' && init?.method === 'GET') {
          return jsonResponse(
            404,
            { Code: 404, Msg: 'proxy not found' },
            'Not Found',
          )
        }
        if (url === '/api/status') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'status error' },
            'Internal Server Error',
          )
        }
        if (url === '/api/store/proxies' && init?.method === 'GET') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'store list error' },
            'Internal Server Error',
          )
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(proxyStore.createProxy(sampleProxy)).rejects.toMatchObject({
      status: 409,
      message: 'proxy already exists',
    })
    await expect(
      proxyStore.updateProxy('ssh', sampleProxy),
    ).rejects.toMatchObject({
      status: 400,
      message: 'invalid port',
    })
    await expect(proxyStore.deleteProxy('ssh')).rejects.toMatchObject({
      status: 500,
      message: 'delete write failed',
    })
    await expect(proxyStore.toggleProxy('ssh', false)).rejects.toMatchObject({
      status: 404,
      message: 'proxy not found',
    })

    // Also verify toggleProxy rejects when getStoreProxy succeeds and updateStoreProxy fails
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/proxies/ssh' && init?.method === 'GET') {
          return jsonResponse(200, sampleProxy)
        }
        if (url === '/api/store/proxies/ssh' && init?.method === 'PUT') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'toggle write failed' },
            'Internal Server Error',
          )
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(proxyStore.toggleProxy('ssh', false)).rejects.toMatchObject({
      status: 500,
      message: 'toggle write failed',
    })

    // Direct fetchStatus and fetchStoreProxies still reject on non-404 errors
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) =>
        jsonResponse(
          500,
          { Code: 500, Msg: `failed ${url}` },
          'Internal Server Error',
        ),
      ),
    )

    await expect(proxyStore.fetchStatus()).rejects.toMatchObject({
      status: 500,
      message: 'failed /api/status',
    })
    await expect(proxyStore.fetchStoreProxies()).rejects.toMatchObject({
      status: 500,
      message: 'failed /api/store/proxies',
    })
  })
})

describe('visitor store mutations decoupled from post-write refresh', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('resolves createVisitor, updateVisitor, and deleteVisitor when follow-up GET fails', async () => {
    const visitorStore = useVisitorStore()

    // createVisitor: POST succeeds, GET /api/store/visitors fails with 500
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/visitors' && init?.method === 'POST') {
          return jsonResponse(200, sampleVisitor)
        }
        if (url === '/api/store/visitors' && init?.method === 'GET') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'visitor refresh 500' },
            'Internal Server Error',
          )
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(
      visitorStore.createVisitor(sampleVisitor),
    ).resolves.toBeUndefined()
    expect(visitorStore.error).toBe('visitor refresh 500')

    // updateVisitor: PUT succeeds, GET /api/store/visitors fails with network error
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/visitors/vis-ssh' && init?.method === 'PUT') {
          return jsonResponse(200, sampleVisitor)
        }
        if (url === '/api/store/visitors' && init?.method === 'GET') {
          throw new TypeError('Failed to fetch')
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(
      visitorStore.updateVisitor('vis-ssh', sampleVisitor),
    ).resolves.toBeUndefined()
    expect(visitorStore.error).toBe('Failed to fetch')

    // deleteVisitor: DELETE succeeds, GET /api/store/visitors fails with 500
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (
          url === '/api/store/visitors/vis-ssh' &&
          init?.method === 'DELETE'
        ) {
          return new Response('', { status: 200 })
        }
        if (url === '/api/store/visitors' && init?.method === 'GET') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'post-delete visitor error' },
            'Internal Server Error',
          )
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(visitorStore.deleteVisitor('vis-ssh')).resolves.toBeUndefined()
    expect(visitorStore.error).toBe('post-delete visitor error')
  })

  it('still rejects visitor write failures and direct fetchStoreVisitors errors', async () => {
    const visitorStore = useVisitorStore()

    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url === '/api/store/visitors' && init?.method === 'POST') {
          return jsonResponse(
            409,
            { Code: 409, Msg: 'visitor already exists' },
            'Conflict',
          )
        }
        if (url === '/api/store/visitors/vis-ssh' && init?.method === 'PUT') {
          return jsonResponse(
            400,
            { Code: 400, Msg: 'invalid bindPort' },
            'Bad Request',
          )
        }
        if (
          url === '/api/store/visitors/vis-ssh' &&
          init?.method === 'DELETE'
        ) {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'visitor delete failed' },
            'Internal Server Error',
          )
        }
        if (url === '/api/store/visitors' && init?.method === 'GET') {
          return jsonResponse(
            500,
            { Code: 500, Msg: 'visitor list failed' },
            'Internal Server Error',
          )
        }
        throw new Error(`Unexpected request: ${init?.method} ${url}`)
      }),
    )

    await expect(
      visitorStore.createVisitor(sampleVisitor),
    ).rejects.toMatchObject({
      status: 409,
      message: 'visitor already exists',
    })
    await expect(
      visitorStore.updateVisitor('vis-ssh', sampleVisitor),
    ).rejects.toMatchObject({
      status: 400,
      message: 'invalid bindPort',
    })
    await expect(visitorStore.deleteVisitor('vis-ssh')).rejects.toMatchObject({
      status: 500,
      message: 'visitor delete failed',
    })
    await expect(visitorStore.fetchStoreVisitors()).rejects.toMatchObject({
      status: 500,
      message: 'visitor list failed',
    })
  })
})
