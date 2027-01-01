import { defineComponent, reactive } from 'vue'
import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import ProxyBackendSection from '../src/components/proxy-form/ProxyBackendSection.vue'
import { createDefaultProxyForm, formToStoreProxy } from '../src/types'

const ConfigFieldStub = defineComponent({
  props: ['label', 'modelValue'],
  emits: ['update:modelValue'],
  template: '<div />',
})

const SlotStub = defineComponent({ template: '<div><slot /></div>' })

const mountSection = (
  pluginType: string,
  pluginConfig: Record<string, unknown>,
) => {
  const form = reactive({
    ...createDefaultProxyForm(),
    pluginType,
    pluginConfig,
  })
  const wrapper = mount(ProxyBackendSection, {
    props: { modelValue: form },
    global: {
      stubs: {
        ConfigField: ConfigFieldStub,
        'el-form-item': SlotStub,
        'el-radio-group': SlotStub,
        'el-radio': SlotStub,
      },
    },
  })
  const http2Switch = () =>
    wrapper
      .findAllComponents(ConfigFieldStub)
      .find((field) => field.props('label') === 'Enable HTTP/2')!
  return { form, http2Switch }
}

describe('ProxyBackendSection', () => {
  it.each(['https2http', 'https2https'])(
    'shows HTTP/2 as enabled for %s when enableHTTP2 is omitted',
    (pluginType) => {
      const { http2Switch } = mountSection(pluginType, {})

      expect(http2Switch().props('modelValue')).toBe(true)
    },
  )

  it('shows HTTP/2 as disabled when enableHTTP2 is false', () => {
    const { http2Switch } = mountSection('https2http', { enableHTTP2: false })

    expect(http2Switch().props('modelValue')).toBe(false)
  })

  it('saves enableHTTP2: false when the switch is turned off', () => {
    const { form, http2Switch } = mountSection('https2http', {})

    http2Switch().vm.$emit('update:modelValue', false)

    expect(formToStoreProxy(form).tcp?.plugin).toMatchObject({
      type: 'https2http',
      enableHTTP2: false,
    })
  })
})
