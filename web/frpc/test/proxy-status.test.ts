import { defineComponent } from 'vue'
import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import StatusPills from '../src/components/StatusPills.vue'
import ProxyCard from '../src/components/ProxyCard.vue'
import {
  getProxyStatusClass,
  normalizeProxyStatusGroup,
  type ProxyStatus,
} from '../src/types'

describe('proxy status helpers', () => {
  it('maps backend phases and frontend statuses to normalized groups', () => {
    expect(normalizeProxyStatusGroup('running')).toBe('running')

    expect(normalizeProxyStatusGroup('start error')).toBe('error')
    expect(normalizeProxyStatusGroup('check failed')).toBe('error')
    expect(normalizeProxyStatusGroup('error')).toBe('error')

    expect(normalizeProxyStatusGroup('new')).toBe('waiting')
    expect(normalizeProxyStatusGroup('wait start')).toBe('waiting')
    expect(normalizeProxyStatusGroup('waiting')).toBe('waiting')

    expect(normalizeProxyStatusGroup('disabled')).toBe('disabled')
    expect(normalizeProxyStatusGroup('closed')).toBe('disabled')

    expect(normalizeProxyStatusGroup('')).toBe('waiting')
    expect(normalizeProxyStatusGroup('unknown-phase')).toBe('waiting')
    expect(normalizeProxyStatusGroup(undefined)).toBe('waiting')
  })

  it('returns matching CSS status classes via getProxyStatusClass', () => {
    expect(getProxyStatusClass('running')).toBe('running')
    expect(getProxyStatusClass('start error')).toBe('error')
    expect(getProxyStatusClass('check failed')).toBe('error')
    expect(getProxyStatusClass('new')).toBe('waiting')
    expect(getProxyStatusClass('wait start')).toBe('waiting')
    expect(getProxyStatusClass('closed')).toBe('disabled')
    expect(getProxyStatusClass('disabled')).toBe('disabled')
    expect(getProxyStatusClass(null)).toBe('waiting')
  })
})

describe('StatusPills', () => {
  it('counts all four normalized groups including Closed and activates .disabled', async () => {
    const items = [
      { status: 'running' },
      { status: 'start error' },
      { status: 'check failed' },
      { status: 'new' },
      { status: 'wait start' },
      { status: 'closed' },
      { status: 'disabled' },
    ]

    const wrapper = mount(StatusPills, {
      props: {
        items,
        modelValue: 'disabled',
      },
    })

    const buttons = wrapper.findAll('button.pill')
    expect(buttons.map((b) => b.text())).toEqual([
      'All 7',
      'Running 1',
      'Error 2',
      'Waiting 2',
      'Closed 2',
    ])

    const closedPill = buttons[4]
    expect(closedPill.classes()).toContain('active')
    expect(closedPill.classes()).toContain('disabled')

    await buttons[2].trigger('click')
    expect(wrapper.emitted('update:modelValue')).toContainEqual(['error'])

    await closedPill.trigger('click')
    expect(wrapper.emitted('update:modelValue')).toContainEqual(['disabled'])
  })
})

describe('ProxyCard', () => {
  const stubs = {
    'el-icon': defineComponent({ template: '<span><slot /></span>' }),
    ActionButton: defineComponent({ template: '<button><slot /></button>' }),
    PopoverMenu: defineComponent({
      template: '<div><slot name="trigger" /><slot /></div>',
    }),
    PopoverMenuItem: defineComponent({ template: '<div><slot /></div>' }),
  }

  it.each([
    ['start error', 'error'],
    ['check failed', 'error'],
    ['wait start', 'waiting'],
    ['new', 'waiting'],
    ['closed', 'disabled'],
    ['disabled', 'disabled'],
    ['running', 'running'],
  ])(
    'keeps raw status "%s" displayed while applying "%s" class',
    (rawStatus, expectedClass) => {
      const proxy: ProxyStatus = {
        name: 'ssh',
        type: 'tcp',
        status: rawStatus,
        err: '',
        local_addr: '127.0.0.1:22',
        plugin: '',
        remote_addr: ':6000',
      }

      const wrapper = mount(ProxyCard, {
        props: { proxy },
        global: { stubs },
      })

      const pill = wrapper.find('.status-pill')
      expect(pill.text()).toBe(rawStatus)
      expect(pill.classes()).toContain(expectedClass)
    },
  )
})
