import { defineComponent } from 'vue'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises, mount } from '@vue/test-utils'
import { ElMessage } from 'element-plus'
import ClientConfigure from '../src/views/ClientConfigure.vue'

function textResponse(
  status: number,
  body: string,
  contentType = 'text/plain',
) {
  return new Response(body, {
    status,
    headers: { 'Content-Type': contentType },
  })
}

const stubs = {
  'el-icon': defineComponent({ template: '<span><slot /></span>' }),
  'el-input': defineComponent({
    props: ['modelValue'],
    emits: ['update:modelValue'],
    template:
      '<textarea :value="modelValue" @input="$emit(\'update:modelValue\', $event.target.value)" />',
  }),
  ActionButton: defineComponent({
    emits: ['click'],
    template:
      '<button class="open-confirm" @click="$emit(\'click\')"><slot /></button>',
  }),
  ConfirmDialog: defineComponent({
    props: ['modelValue'],
    emits: ['confirm', 'update:modelValue'],
    template:
      '<button v-if="modelValue" class="confirm-upload" @click="$emit(\'confirm\')">Confirm</button>',
  }),
}

describe('ClientConfigure save vs reload error handling', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('shows save failure message and skips reload when saveConfig fails', async () => {
    const errorSpy = vi
      .spyOn(ElMessage, 'error')
      .mockImplementation(() => ({ close: () => {} }) as any)

    const calls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        calls.push(`${init?.method || 'GET'} ${url}`)
        if (url === '/api/config' && init?.method === 'GET') {
          return textResponse(200, 'serverPort = 7000\n')
        }
        if (url === '/api/config' && init?.method === 'PUT') {
          return textResponse(
            500,
            JSON.stringify({ Code: 500, Msg: 'permission denied' }),
            'application/json',
          )
        }
        throw new Error(`Unexpected call: ${url}`)
      }),
    )

    const wrapper = mount(ClientConfigure, { global: { stubs } })
    await flushPromises()

    await wrapper.find('.open-confirm').trigger('click')
    await wrapper.find('.confirm-upload').trigger('click')
    await flushPromises()

    expect(calls).toEqual(['GET /api/config', 'PUT /api/config'])
    expect(errorSpy).toHaveBeenCalledWith(
      'Save configuration failed: permission denied',
    )
  })

  it('shows saved-but-reload-failed message when saveConfig succeeds and reload fails', async () => {
    const errorSpy = vi
      .spyOn(ElMessage, 'error')
      .mockImplementation(() => ({ close: () => {} }) as any)

    const calls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        calls.push(`${init?.method || 'GET'} ${url}`)
        if (url === '/api/config' && init?.method === 'GET') {
          return textResponse(200, 'serverPort = 7000\n')
        }
        if (url === '/api/config' && init?.method === 'PUT') {
          return textResponse(200, '')
        }
        if (url === '/api/reload') {
          return textResponse(
            400,
            JSON.stringify({ Code: 400, Msg: 'invalid syntax at line 2' }),
            'application/json',
          )
        }
        throw new Error(`Unexpected call: ${url}`)
      }),
    )

    const wrapper = mount(ClientConfigure, { global: { stubs } })
    await flushPromises()

    await wrapper.find('.open-confirm').trigger('click')
    await wrapper.find('.confirm-upload').trigger('click')
    await flushPromises()

    expect(calls).toEqual([
      'GET /api/config',
      'PUT /api/config',
      'GET /api/reload',
    ])
    expect(errorSpy).toHaveBeenCalledWith(
      'Configuration saved, but reload failed: invalid syntax at line 2',
    )
  })
})
