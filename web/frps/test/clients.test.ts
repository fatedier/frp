import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { shallowMount } from '@vue/test-utils'
import { getClientsV2 } from '../src/api/client'
import ClientCard from '../src/components/ClientCard.vue'
import Clients from '../src/views/Clients.vue'

vi.mock('../src/api/client', () => ({ getClientsV2: vi.fn() }))

const listClients = vi.mocked(getClientsV2)

function delayedPage(key: string, delay: number) {
  const item = {
    key,
    user: '',
    clientID: key,
    runID: key,
    hostname: key,
    firstConnectedAt: 1,
    lastConnectedAt: 1,
    online: true,
  }
  const page = { page: 1, pageSize: 10, total: 1, items: [item] }
  return new Promise<typeof page>((resolve) =>
    setTimeout(() => resolve(page), delay),
  )
}

function mountClients() {
  return shallowMount(Clients, {
    global: { directives: { loading: {} } },
  })
}

describe('Clients auto-refresh', () => {
  beforeEach(() => {
    vi.useFakeTimers()
  })

  afterEach(() => {
    vi.useRealTimers()
    listClients.mockReset()
  })

  it('renders slow responses and resumes polling after each one', async () => {
    listClients
      .mockImplementationOnce(() => delayedPage('initial', 6000))
      .mockImplementation(() => delayedPage('refreshed', 6000))
    const wrapper = mountClients()

    await vi.advanceTimersByTimeAsync(6000)
    expect(wrapper.getComponent(ClientCard).props('client').key).toBe('initial')
    await vi.advanceTimersByTimeAsync(10000)
    expect(wrapper.getComponent(ClientCard).props('client').key).toBe(
      'refreshed',
    )
    expect(listClients).toHaveBeenCalledTimes(2)
  })

  it('retries on the next tick after a failed request', async () => {
    listClients
      .mockRejectedValueOnce(new Error('Temporary failure'))
      .mockImplementation(() => delayedPage('recovered', 10))
    const wrapper = mountClients()

    await vi.advanceTimersByTimeAsync(5010)
    expect(listClients).toHaveBeenCalledTimes(2)
    expect(wrapper.getComponent(ClientCard).props('client').key).toBe(
      'recovered',
    )
  })

  it('keeps a new filter request active when the old request finishes', async () => {
    listClients
      .mockImplementationOnce(() => delayedPage('old', 6000))
      .mockImplementation(() => delayedPage('online', 7000))
    const wrapper = mountClients()

    await vi.advanceTimersByTimeAsync(4000)
    await wrapper.findAll('.status-tab')[1].trigger('click')
    expect(listClients).toHaveBeenLastCalledWith(
      expect.objectContaining({ status: 'online' }),
    )
    await vi.advanceTimersByTimeAsync(2000)
    expect(wrapper.findComponent(ClientCard).exists()).toBe(false)
    await vi.advanceTimersByTimeAsync(5000)
    expect(wrapper.getComponent(ClientCard).props('client').key).toBe('online')
    expect(listClients).toHaveBeenCalledTimes(2)
  })
})
