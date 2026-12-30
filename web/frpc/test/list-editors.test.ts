import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import KeyValueEditor from '../src/components/KeyValueEditor.vue'
import StringListEditor from '../src/components/StringListEditor.vue'

describe('list editors inside a form', () => {
  // Pressing Enter in any field of a form clicks its first submit button.
  it.each([
    [
      'KeyValueEditor',
      () =>
        mount(KeyValueEditor, {
          props: { modelValue: [{ key: 'team', value: 'edge' }] },
        }),
    ],
    [
      'StringListEditor',
      () => mount(StringListEditor, { props: { modelValue: ['alice'] } }),
    ],
  ])('%s renders no submit button', (_name, mountEditor) => {
    const types = mountEditor()
      .findAll('button')
      .map((button) => (button.element as HTMLButtonElement).type)

    expect(types).toEqual(['button', 'button'])
  })
})
