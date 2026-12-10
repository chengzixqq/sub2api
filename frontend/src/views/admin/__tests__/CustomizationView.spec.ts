import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import CustomizationView from '../CustomizationView.vue'
import Select from '@/components/common/Select.vue'
import Toggle from '@/components/common/Toggle.vue'

import { alignmentDefaults, alignmentFields, mutationDefaults, schema } from '@/components/admin/customization/__tests__/alignmentSchema'
import { requestMutationFields } from '@/components/admin/customization/requestMutation'

const { getSchema, getSettings, applyPreset, updateSettings, resetField, showError } = vi.hoisted(() => ({
  resetField: vi.fn(),
  getSchema: vi.fn(),
  getSettings: vi.fn(),
  applyPreset: vi.fn(),
  updateSettings: vi.fn(),
  showError: vi.fn(),
}))

vi.mock('@/api/admin/settings', () => ({
  default: {},
  getClaudeCustomizationSchema: getSchema,
  getClaudeCustomization: getSettings,
  resetClaudeCustomizationField: resetField,
  resetClaudeCustomization: resetField,
  applyClaudeCustomizationPreset: applyPreset,
  updateClaudeCustomization: updateSettings,
}))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError }) }))
vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string) => key, te: () => false, tm: () => [], rt: (value: string) => value }),
}))

const policy = {
  preset: 'custom',
  fallback_policy: 'native_passthrough',
  thinking_prefilter_enabled: false,
  thinking_signature_retry_enabled: false,
  thinking_tool_downgrade_retry_enabled: false,
  beta_policy_mode: 'capability_aware',
  unknown_beta_action: 'pass_on_native_only',
  fingerprint_unification: true,
  metadata_passthrough: true,
  url_redaction_enabled: true,
  ...alignmentDefaults,
}

const unchangedAlignment = {
  context_management_missing_beta: '', request_id_mode: '', cache_control_limit_mode: '',
  unknown_beta_header: '', models_catalog: '', upstream_header_passthrough: '', thinking_cache_control: '',
  bedrock_cc_context_management: '',
}

// What the server stores: the preset and alignment values plus the six opt-in switches.
// An unchanged switch is left out of a save, so expected payloads are built from `policy`.
const stored = { ...policy, ...mutationDefaults }

function renderView(options: { attachTo?: HTMLElement } = {}) {
  return mount(CustomizationView, {
    ...options,
    global: { stubs: { AppLayout: { template: '<main><slot /></main>' }, Icon: true, PlatformIcon: true } },
  })
}

function mutationToggle(wrapper: ReturnType<typeof renderView>, key: string) {
  return wrapper.get(`[data-mutation-field="${key}"]`).getComponent(Toggle)
}

function tab(wrapper: ReturnType<typeof renderView>, provider: string) {
  return wrapper.get(`[data-provider-tab="${provider}"]`)
}

describe('CustomizationView native settings UI', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    getSchema.mockResolvedValue(schema)
    getSettings.mockResolvedValue({ global: { ...stored } })
    updateSettings.mockImplementation(async (value) => ({
      global: { ...stored, ...Object.fromEntries(Object.entries(value).filter(([, entry]) => entry !== '')) },
    }))
    applyPreset.mockResolvedValue({ global: { ...stored, preset: 'official', fallback_policy: 'strict' } })
  })

  it('recovers the whole corrupt document through the reset endpoint',async()=>{
    getSettings.mockRejectedValueOnce({reason:'CLAUDE_CUSTOMIZATION_CORRUPT'})
    const wrapper=renderView()
    await flushPromises()
    await wrapper.get('[data-reset-all]').trigger('click')
    await flushPromises()
    expect(resetField).toHaveBeenCalledWith()
    expect(getSettings).toHaveBeenCalledTimes(2)
  })

  it('repairs only the selected invalid field', async () => {
    getSettings.mockResolvedValueOnce({ global: policy, invalid_fields: ['request_id_mode', 'preset'] })
    resetField.mockResolvedValueOnce({ global: policy, invalid_fields: ['preset'] })
    const wrapper = renderView()
    await flushPromises()
    await wrapper.get('[data-reset-field="request_id_mode"]').trigger('click')
    await flushPromises()
    expect(resetField).toHaveBeenCalledWith('request_id_mode')
    expect(getSettings).toHaveBeenCalledOnce()
    expect(wrapper.find('[data-reset-field="preset"]').exists()).toBe(true)
    expect(wrapper.find('[data-reset-field="request_id_mode"]').exists()).toBe(false)
    expect(updateSettings).not.toHaveBeenCalled()
  })

  it('keeps unrelated unsaved fields and their save intent when resetting one field', async () => {
    getSettings.mockResolvedValueOnce({ global: stored, invalid_fields: ['request_id_mode'] })
    resetField.mockResolvedValueOnce({ global: stored })
    const wrapper = renderView()
    await flushPromises()
    const alignment = wrapper.get('[data-field="cache_control_limit_mode"]').getComponent(Select)
    alignment.vm.$emit('update:modelValue', 'reject')
    await flushPromises()
    const resetTarget = wrapper.get('[data-field="request_id_mode"]').getComponent(Select)
    resetTarget.vm.$emit('update:modelValue', 'fill')
    const privacyToggle = wrapper.findAllComponents(Toggle).find(item => item.attributes('aria-label')?.includes('url_redaction_enabled'))!
    await privacyToggle.trigger('click')
    await mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').trigger('click')
    await mutationToggle(wrapper, 'gemini_identity_patch_enabled').trigger('click')
    await wrapper.get('[data-reset-field="request_id_mode"]').trigger('click')
    await flushPromises()
    expect(alignment.props('modelValue')).toBe('reject')
    expect(resetTarget.props('modelValue')).toBe('passthrough')
    expect(privacyToggle.props('modelValue')).toBe(false)
    expect(mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').props('modelValue')).toBe(true)
    expect(mutationToggle(wrapper, 'gemini_identity_patch_enabled').props('modelValue')).toBe(true)
    for (const provider of ['claude', 'openai', 'gemini']) expect(tab(wrapper, provider).find('[data-unsaved]').exists()).toBe(true)
    expect(wrapper.find('[data-reset-field]').exists()).toBe(false)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({
      ...policy, ...unchangedAlignment, cache_control_limit_mode: 'reject', url_redaction_enabled: false,
      openai_rejected_field_retry_enabled: true, gemini_identity_patch_enabled: true,
    })
    wrapper.unmount()
  })

  it('clears repaired stored-field warnings after saving valid values', async () => {
    getSettings.mockResolvedValueOnce({ global: stored, invalid_fields: ['request_id_mode', 'gemini_identity_patch_enabled'] })
    const wrapper = renderView()
    await flushPromises()
    wrapper.get('[data-field="request_id_mode"]').getComponent(Select).vm.$emit('update:modelValue', 'fill')
    await mutationToggle(wrapper, 'gemini_identity_patch_enabled').trigger('click')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(wrapper.find('[data-reset-field]').exists()).toBe(false)
    expect(wrapper.get('[role="status"]').text()).toContain('common.saved')
    wrapper.unmount()
  })

  it('clears normalized stored-field warnings after a preset is saved', async () => {
    getSettings.mockResolvedValueOnce({ global: stored, invalid_fields: ['preset'] })
    const wrapper = renderView()
    await flushPromises()
    wrapper.getComponent(Select).vm.$emit('update:modelValue', 'official')
    await flushPromises()
    expect(wrapper.find('[data-reset-field]').exists()).toBe(false)
    expect(wrapper.getComponent(Select).props('modelValue')).toBe('official')
    wrapper.unmount()
  })

  it('preserves unsaved alignment fields through a preset change and saves them later', async () => {
    const wrapper = renderView()
    await flushPromises()
    const alignment = wrapper.get('[data-field="cache_control_limit_mode"]').getComponent(Select)
    alignment.vm.$emit('update:modelValue', 'reject')
    await flushPromises()
    wrapper.getComponent(Select).vm.$emit('update:modelValue', 'official')
    await flushPromises()
    expect(alignment.props('modelValue')).toBe('reject')
    expect(tab(wrapper, 'claude').find('[data-unsaved]').exists()).toBe(true)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({
      ...policy, ...unchangedAlignment, preset: 'official', fallback_policy: 'strict', cache_control_limit_mode: 'reject',
    })
    wrapper.unmount()
  })

  it('uses shared selects and switches with descriptions instead of raw controls', async () => {
    const wrapper = renderView()
    await flushPromises()
    expect(wrapper.findAllComponents(Select)).toHaveLength(4 + alignmentFields.length)
    expect(wrapper.findAllComponents(Toggle)).toHaveLength(6 + requestMutationFields.length)
    expect(wrapper.find('input[type="checkbox"]').exists()).toBe(false)
    expect(wrapper.find('select').exists()).toBe(false)
    for (const toggle of wrapper.findAllComponents(Toggle)) {
      const id = toggle.attributes('aria-describedby')
      expect(id).toBeTruthy()
      const description = wrapper.get(`[id="${id}"]`).text()
      // Preset-managed switches carry one hint. Opt-in switches spell out off, on and the 0.2.26 behavior.
      if (id!.endsWith('-notes')) {
        for (const note of ['.off', '.on', '.legacy']) expect(description).toContain(note)
      } else {
        expect(description).toContain('.hint')
      }
      expect(toggle.attributes('aria-label')).toContain('.label')
    }
    wrapper.unmount()
  })

  it('keeps editable defaults hidden until the initial settings request finishes', async () => {
    let finish!: (value: unknown) => void
    getSettings.mockReturnValue(new Promise((resolve) => { finish = resolve }))
    const wrapper = renderView()
    expect(wrapper.findAllComponents(Toggle)).toHaveLength(0)
    expect(wrapper.find('form').exists()).toBe(false)
    finish({ global: { ...policy } })
    await flushPromises()
    expect(wrapper.find('form').exists()).toBe(true)
    wrapper.unmount()
  })

  it('offers retry without allowing defaults to be saved after a load failure', async () => {
    getSettings.mockRejectedValueOnce(new Error('load failed'))
    const wrapper = renderView()
    await flushPromises()
    expect(wrapper.find('form').exists()).toBe(false)
    expect(showError).toHaveBeenCalledOnce()
    await wrapper.get('[data-testid="customization-retry"]').trigger('click')
    await flushPromises()
    expect(getSettings).toHaveBeenCalledTimes(2)
    expect(wrapper.find('form').exists()).toBe(true)
    expect(updateSettings).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('preserves the sparse policy values when switching a boolean and saving', async () => {
    const wrapper = renderView()
    await flushPromises()
    const toggle = wrapper.findAllComponents(Toggle).find((item) => item.attributes('aria-label').includes('url_redaction_enabled'))!
    await toggle.trigger('click')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment, url_redaction_enabled: false, preset: 'custom' })
    expect(wrapper.get('[role="status"]').text()).toContain('common.saved')
    wrapper.unmount()
  })

  it('switches from magic to custom when enabling signature retries', async () => {
    getSettings.mockResolvedValueOnce({ global: { ...policy, preset: 'magic' } })
    const wrapper = renderView()
    await flushPromises()
    const toggle = wrapper.findAllComponents(Toggle).find((item) => item.attributes('aria-label').includes('thinking_signature_retry_enabled'))!
    await toggle.trigger('click')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment, preset: 'custom', thinking_signature_retry_enabled: true })
    wrapper.unmount()
  })

  it('applies presets through the existing endpoint and locks competing changes', async () => {
    let finish!: (value: unknown) => void
    applyPreset.mockReturnValue(new Promise((resolve) => { finish = resolve }))
    const wrapper = renderView()
    await flushPromises()
    wrapper.getComponent(Select).vm.$emit('update:modelValue', 'official')
    await flushPromises()
    expect(applyPreset).toHaveBeenCalledWith('official')
    expect(wrapper.findAllComponents(Toggle).every((item) => item.props('disabled'))).toBe(true)
    finish({ global: { ...policy, preset: 'official', fallback_policy: 'strict' } })
    await flushPromises()
    expect(wrapper.getComponent(Select).props('modelValue')).toBe('official')
    expect(wrapper.findAllComponents(Toggle).every((item) => !item.props('disabled'))).toBe(true)
    wrapper.unmount()
  })

  it('preserves edits and unlocks controls when saving fails', async () => {
    updateSettings.mockRejectedValueOnce(new Error('save failed'))
    const wrapper = renderView()
    await flushPromises()
    const toggle = wrapper.findAllComponents(Toggle).find((item) => item.attributes('aria-label').includes('url_redaction_enabled'))!
    await toggle.trigger('click')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(showError).toHaveBeenCalledOnce()
    expect(toggle.props('modelValue')).toBe(false)
    expect(toggle.props('disabled')).toBe(false)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('loads the schema alongside settings and moves only alignment fields into their section', async () => {
    let finish!: (value: unknown) => void
    getSchema.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const wrapper = renderView()
    expect(getSchema).toHaveBeenCalledOnce()
    expect(getSettings).toHaveBeenCalledOnce()
    expect(wrapper.find('form').exists()).toBe(false)
    finish(schema)
    await flushPromises()
    expect(wrapper.findAll('[data-field]').map(row => row.attributes('data-field'))).toEqual(alignmentFields.map(f => f.key))
    const compatibility = wrapper.get('section[aria-labelledby="customization-compatibility"]')
    expect(compatibility.text()).not.toContain('cache_control_limit_mode')
    wrapper.unmount()
  })

  it('sends only the changed alignment value without changing the preset or other fields', async () => {
    const global = { ...policy, preset: 'magic', thinking_cache_control: 'passthrough' }
    getSettings.mockResolvedValueOnce({ global })
    const wrapper = renderView()
    await flushPromises()
    const select = wrapper.get('[data-field="cache_control_limit_mode"]').getComponent(Select)
    select.vm.$emit('update:modelValue', 'reject')
    await flushPromises()
    expect(wrapper.getComponent(Select).props('modelValue')).toBe('magic')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({ ...global, ...unchangedAlignment, cache_control_limit_mode: 'reject' })
    wrapper.unmount()
  })


  it('sends empty strings for all seven alignment fields when none was edited', async () => {
    const wrapper = renderView()
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment })
    wrapper.unmount()
  })

  it.each(alignmentFields)('displays the schema default when $key is absent', async (field) => {
    const global: Record<string, unknown> = { ...policy }
    delete global[field.key]
    getSettings.mockResolvedValueOnce({ global })
    const wrapper = renderView()
    await flushPromises()
    expect(wrapper.get(`[data-field="${field.key}"]`).getComponent(Select).props('modelValue')).toBe(field.default)
    wrapper.unmount()
  })

  it.each([undefined, null, false])('does not serialize a non-string sibling (%s) when another field changes', async (value) => {
    getSettings.mockResolvedValueOnce({ global: { ...policy, request_id_mode: value } })
    const wrapper = renderView()
    await flushPromises()
    expect(wrapper.get('[data-field="request_id_mode"]').getComponent(Select).props('modelValue')).toBe('passthrough')
    wrapper.get('[data-field="cache_control_limit_mode"]').getComponent(Select).vm.$emit('update:modelValue', 'reject')
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment, cache_control_limit_mode: 'reject' })
    expect(wrapper.get('[data-field="request_id_mode"]').getComponent(Select).props('modelValue')).toBe('passthrough')
    wrapper.unmount()
  })

  it('uses the schema default rather than a hardcoded default for an absent field', async () => {
    getSchema.mockResolvedValueOnce(schema.map(field => field.key === 'request_id_mode' ? { ...field, default: 'fill' } : field))
    const global: Record<string, unknown> = { ...policy }
    delete global.request_id_mode
    getSettings.mockResolvedValueOnce({ global })
    const wrapper = renderView()
    await flushPromises()
    expect(wrapper.get('[data-field="request_id_mode"]').getComponent(Select).props('modelValue')).toBe('fill')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment })
    wrapper.unmount()
  })

  it('refreshes server values and clears edited alignment fields after a successful save', async () => {
    updateSettings.mockResolvedValueOnce({ global: { ...policy, request_id_mode: 'fill', unknown_beta_header: 'reject' } })
    const wrapper = renderView()
    await flushPromises()
    wrapper.get('[data-field="request_id_mode"]').getComponent(Select).vm.$emit('update:modelValue', 'fill')
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenNthCalledWith(1, { ...policy, ...unchangedAlignment, request_id_mode: 'fill' })
    expect(wrapper.get('[data-field="unknown_beta_header"]').getComponent(Select).props('modelValue')).toBe('reject')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenNthCalledWith(2, { ...policy, ...unchangedAlignment })
    wrapper.unmount()
  })

  it('keeps edited alignment fields for a retry after a failed save', async () => {
    updateSettings.mockRejectedValueOnce(new Error('save failed'))
    const wrapper = renderView()
    await flushPromises()
    wrapper.get('[data-field="request_id_mode"]').getComponent(Select).vm.$emit('update:modelValue', 'fill')
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenNthCalledWith(2, { ...policy, ...unchangedAlignment, request_id_mode: 'fill' })
    wrapper.unmount()
  })

  it('retains unsaved request ID alignment edits after applying a preset', async () => {
    const wrapper = renderView()
    await flushPromises()
    wrapper.get('[data-field="request_id_mode"]').getComponent(Select).vm.$emit('update:modelValue', 'fill')
    await flushPromises()
    wrapper.getComponent(Select).vm.$emit('update:modelValue', 'official')
    await flushPromises()
    expect(wrapper.get('[data-field="request_id_mode"]').getComponent(Select).props('modelValue')).toBe('fill')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment, preset: 'official', fallback_policy: 'strict', request_id_mode: 'fill' })
    wrapper.unmount()
  })

  it('keeps all seven persisted alignment values when applying a preset', async () => {
    const global = { ...policy, cache_control_limit_mode: 'passthrough', request_id_mode: 'fill' }
    getSettings.mockResolvedValueOnce({ global })
    applyPreset.mockResolvedValueOnce({ global: { ...global, preset: 'official', fallback_policy: 'strict' } })
    const wrapper = renderView()
    await flushPromises()
    wrapper.getComponent(Select).vm.$emit('update:modelValue', 'official')
    await flushPromises()
    expect(wrapper.getComponent(Select).props('modelValue')).toBe('official')
    for (const [key, value] of Object.entries({ ...alignmentDefaults, cache_control_limit_mode: 'passthrough', request_id_mode: 'fill' })) {
      expect(wrapper.get(`[data-field="${key}"]`).getComponent(Select).props('modelValue')).toBe(value)
    }
    wrapper.unmount()
  })

  describe('vendor tabs', () => {
    it('offers Claude, OpenAI and Gemini as tabs wired to their panels', async () => {
      const wrapper = renderView()
      await flushPromises()
      const tabs = wrapper.get('[role="tablist"]').findAll('[role="tab"]')
      expect(tabs.map(item => item.attributes('data-provider-tab'))).toEqual(['claude', 'openai', 'gemini'])
      expect(tabs.map(item => item.attributes('aria-selected'))).toEqual(['true', 'false', 'false'])
      expect(tabs.map(item => item.attributes('tabindex'))).toEqual(['0', '-1', '-1'])
      for (const item of tabs) {
        const panel = wrapper.get(`[id="${item.attributes('aria-controls')}"]`)
        expect(panel.attributes('role')).toBe('tabpanel')
        expect(panel.attributes('aria-labelledby')).toBe(item.attributes('id'))
      }
      expect(wrapper.get('#customization-panel-claude').isVisible()).toBe(true)
      expect(wrapper.get('#customization-panel-openai').isVisible()).toBe(false)
      wrapper.unmount()
    })

    it('puts each opt-in switch in its own vendor panel', async () => {
      const wrapper = renderView()
      await flushPromises()
      const keysIn = (provider: string) => wrapper.get(`#customization-panel-${provider}`)
        .findAll('[data-mutation-field]').map(row => row.attributes('data-mutation-field'))
      expect(keysIn('claude')).toEqual(['thinking_budget_retry_enabled'])
      expect(keysIn('openai')).toEqual(['openai_rejected_field_retry_enabled', 'openai_encrypted_reasoning_retry_enabled'])
      expect(keysIn('gemini')).toEqual(['gemini_signature_cleanup_enabled', 'gemini_signature_retry_enabled', 'gemini_identity_patch_enabled'])
      // The preset and the Claude-only sections stay out of the other vendors' panels.
      expect(wrapper.get('#customization-panel-claude').find('#customization-preset').exists()).toBe(true)
      expect(wrapper.get('#customization-panel-openai').findAllComponents(Select)).toHaveLength(0)
      expect(wrapper.get('#customization-panel-gemini').findAllComponents(Select)).toHaveLength(0)
      wrapper.unmount()
    })

    it('shows the chosen vendor panel and hides the others', async () => {
      const wrapper = renderView()
      await flushPromises()
      await tab(wrapper, 'gemini').trigger('click')
      expect(tab(wrapper, 'gemini').attributes('aria-selected')).toBe('true')
      expect(tab(wrapper, 'claude').attributes('aria-selected')).toBe('false')
      expect(wrapper.get('#customization-panel-gemini').isVisible()).toBe(true)
      expect(wrapper.get('#customization-panel-claude').isVisible()).toBe(false)
      wrapper.unmount()
    })

    it('moves between vendors with the arrow, Home and End keys and keeps focus on the selected tab', async () => {
      const wrapper = renderView({ attachTo: document.body })
      await flushPromises()
      const press = async (provider: string, key: string) => {
        await tab(wrapper, provider).trigger('keydown', { key })
        await flushPromises()
      }
      await press('claude', 'ArrowRight')
      expect(tab(wrapper, 'openai').attributes('aria-selected')).toBe('true')
      expect(document.activeElement).toBe(tab(wrapper, 'openai').element)
      await press('openai', 'End')
      expect(document.activeElement).toBe(tab(wrapper, 'gemini').element)
      await press('gemini', 'ArrowRight')
      expect(tab(wrapper, 'claude').attributes('aria-selected')).toBe('true')
      await press('claude', 'ArrowLeft')
      expect(tab(wrapper, 'gemini').attributes('aria-selected')).toBe('true')
      await press('gemini', 'Home')
      expect(document.activeElement).toBe(tab(wrapper, 'claude').element)
      await press('claude', 'a')
      expect(tab(wrapper, 'claude').attributes('aria-selected')).toBe('true')
      wrapper.unmount()
    })
  })

  describe('opt-in rewrite and retry switches', () => {
    it('shows every switch off when the server has never stored one', async () => {
      getSettings.mockResolvedValueOnce({ global: { ...policy } })
      const wrapper = renderView()
      await flushPromises()
      for (const { key } of requestMutationFields) expect(mutationToggle(wrapper, key).props('modelValue')).toBe(false)
      wrapper.unmount()
    })

    it('loads stored switches and treats a malformed value as off', async () => {
      getSettings.mockResolvedValueOnce({
        global: { ...stored, openai_rejected_field_retry_enabled: true, gemini_identity_patch_enabled: 'true', gemini_signature_retry_enabled: null },
      })
      const wrapper = renderView()
      await flushPromises()
      expect(mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').props('modelValue')).toBe(true)
      expect(mutationToggle(wrapper, 'gemini_identity_patch_enabled').props('modelValue')).toBe(false)
      expect(mutationToggle(wrapper, 'gemini_signature_retry_enabled').props('modelValue')).toBe(false)
      // Off is the stored state from here on: turning one on and back off is not an edit.
      await mutationToggle(wrapper, 'gemini_signature_retry_enabled').trigger('click')
      await mutationToggle(wrapper, 'gemini_signature_retry_enabled').trigger('click')
      expect(wrapper.find('[data-unsaved]').exists()).toBe(false)
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment })
      wrapper.unmount()
    })

    it('saves only the switch that changed and leaves the preset alone', async () => {
      getSettings.mockResolvedValueOnce({ global: { ...stored, preset: 'magic' } })
      const wrapper = renderView()
      await flushPromises()
      await tab(wrapper, 'openai').trigger('click')
      await mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').trigger('click')
      expect(wrapper.getComponent(Select).props('modelValue')).toBe('magic')
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(updateSettings).toHaveBeenCalledWith({
        ...policy, ...unchangedAlignment, preset: 'magic', openai_rejected_field_retry_enabled: true,
      })
      expect(mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').props('modelValue')).toBe(true)
      expect(wrapper.get('[role="status"]').text()).toContain('common.saved')
      wrapper.unmount()
    })

    it('sends an explicit false when a stored switch is turned off', async () => {
      getSettings.mockResolvedValueOnce({ global: { ...stored, gemini_signature_cleanup_enabled: true } })
      const wrapper = renderView()
      await flushPromises()
      await mutationToggle(wrapper, 'gemini_signature_cleanup_enabled').trigger('click')
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment, gemini_signature_cleanup_enabled: false })
      wrapper.unmount()
    })

    it('keeps unsaved edits while switching vendors and saves every vendor in one request', async () => {
      const wrapper = renderView()
      await flushPromises()
      await mutationToggle(wrapper, 'thinking_budget_retry_enabled').trigger('click')
      await tab(wrapper, 'openai').trigger('click')
      await mutationToggle(wrapper, 'openai_encrypted_reasoning_retry_enabled').trigger('click')
      await tab(wrapper, 'gemini').trigger('click')
      await mutationToggle(wrapper, 'gemini_signature_retry_enabled').trigger('click')
      await tab(wrapper, 'claude').trigger('click')
      expect(mutationToggle(wrapper, 'thinking_budget_retry_enabled').props('modelValue')).toBe(true)
      expect(mutationToggle(wrapper, 'openai_encrypted_reasoning_retry_enabled').props('modelValue')).toBe(true)
      expect(mutationToggle(wrapper, 'gemini_signature_retry_enabled').props('modelValue')).toBe(true)
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(updateSettings).toHaveBeenCalledOnce()
      expect(updateSettings).toHaveBeenCalledWith({
        ...policy, ...unchangedAlignment,
        thinking_budget_retry_enabled: true, openai_encrypted_reasoning_retry_enabled: true, gemini_signature_retry_enabled: true,
      })
      wrapper.unmount()
    })

    it('marks the vendors that hold unsaved edits until they are saved', async () => {
      const wrapper = renderView()
      await flushPromises()
      expect(wrapper.find('[data-unsaved]').exists()).toBe(false)
      expect(wrapper.find('[data-unsaved-status]').exists()).toBe(false)
      await tab(wrapper, 'gemini').trigger('click')
      await mutationToggle(wrapper, 'gemini_identity_patch_enabled').trigger('click')
      expect(tab(wrapper, 'gemini').get('[data-unsaved]').text()).toBe('admin.customization.unsaved')
      expect(tab(wrapper, 'claude').find('[data-unsaved]').exists()).toBe(false)
      expect(tab(wrapper, 'openai').find('[data-unsaved]').exists()).toBe(false)
      expect(wrapper.get('[data-unsaved-status]').text()).toBe('admin.customization.unsaved')
      await mutationToggle(wrapper, 'gemini_identity_patch_enabled').trigger('click')
      expect(wrapper.find('[data-unsaved]').exists()).toBe(false)
      await mutationToggle(wrapper, 'gemini_identity_patch_enabled').trigger('click')
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(wrapper.find('[data-unsaved]').exists()).toBe(false)
      expect(wrapper.find('[data-unsaved-status]').exists()).toBe(false)
      wrapper.unmount()
    })

    it('marks Claude as unsaved when one of its preset fields changes', async () => {
      const wrapper = renderView()
      await flushPromises()
      const toggle = wrapper.findAllComponents(Toggle).find((item) => item.attributes('aria-label')?.includes('url_redaction_enabled'))!
      await toggle.trigger('click')
      expect(tab(wrapper, 'claude').find('[data-unsaved]').exists()).toBe(true)
      expect(tab(wrapper, 'openai').find('[data-unsaved]').exists()).toBe(false)
      wrapper.unmount()
    })

    it('keeps stored switches when a preset is applied', async () => {
      const global = { ...stored, openai_rejected_field_retry_enabled: true, gemini_identity_patch_enabled: true }
      getSettings.mockResolvedValueOnce({ global })
      applyPreset.mockResolvedValueOnce({ global: { ...global, preset: 'official', fallback_policy: 'strict' } })
      const wrapper = renderView()
      await flushPromises()
      wrapper.getComponent(Select).vm.$emit('update:modelValue', 'official')
      await flushPromises()
      expect(wrapper.getComponent(Select).props('modelValue')).toBe('official')
      expect(mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').props('modelValue')).toBe(true)
      expect(mutationToggle(wrapper, 'gemini_identity_patch_enabled').props('modelValue')).toBe(true)
      expect(mutationToggle(wrapper, 'thinking_budget_retry_enabled').props('modelValue')).toBe(false)
      expect(wrapper.find('[data-unsaved]').exists()).toBe(false)
      wrapper.unmount()
    })

    it('keeps unsaved switch edits across a preset change and still saves them', async () => {
      getSettings.mockResolvedValueOnce({ global: { ...stored, openai_rejected_field_retry_enabled: true } })
      applyPreset.mockResolvedValueOnce({
        global: { ...stored, openai_rejected_field_retry_enabled: true, preset: 'official', fallback_policy: 'strict' },
      })
      const wrapper = renderView()
      await flushPromises()
      await mutationToggle(wrapper, 'gemini_signature_cleanup_enabled').trigger('click')
      await mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').trigger('click')
      wrapper.getComponent(Select).vm.$emit('update:modelValue', 'official')
      await flushPromises()
      expect(applyPreset).toHaveBeenCalledWith('official')
      expect(mutationToggle(wrapper, 'gemini_signature_cleanup_enabled').props('modelValue')).toBe(true)
      expect(mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').props('modelValue')).toBe(false)
      // The preset is saved, the switches are not: the page says so instead of reporting "saved".
      expect(wrapper.find('[role="status"]').exists()).toBe(false)
      expect(wrapper.find('[data-unsaved-status]').exists()).toBe(true)
      expect(tab(wrapper, 'gemini').find('[data-unsaved]').exists()).toBe(true)
      expect(tab(wrapper, 'openai').find('[data-unsaved]').exists()).toBe(true)
      expect(tab(wrapper, 'claude').find('[data-unsaved]').exists()).toBe(false)
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(updateSettings).toHaveBeenCalledWith({
        ...policy, ...unchangedAlignment, preset: 'official', fallback_policy: 'strict',
        gemini_signature_cleanup_enabled: true, openai_rejected_field_retry_enabled: false,
      })
      wrapper.unmount()
    })

    it('keeps switch edits and the unsaved marker when saving fails, then retries with them', async () => {
      updateSettings.mockRejectedValueOnce(new Error('save failed'))
      const wrapper = renderView()
      await flushPromises()
      await mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').trigger('click')
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(showError).toHaveBeenCalledOnce()
      expect(mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').props('modelValue')).toBe(true)
      expect(mutationToggle(wrapper, 'openai_rejected_field_retry_enabled').props('disabled')).toBe(false)
      expect(tab(wrapper, 'openai').find('[data-unsaved]').exists()).toBe(true)
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(updateSettings).toHaveBeenNthCalledWith(2, { ...policy, ...unchangedAlignment, openai_rejected_field_retry_enabled: true })
      wrapper.unmount()
    })

    it('adopts the server value of an untouched switch after saving something else', async () => {
      updateSettings.mockResolvedValueOnce({ global: { ...stored, url_redaction_enabled: false, gemini_signature_retry_enabled: true } })
      const wrapper = renderView()
      await flushPromises()
      const toggle = wrapper.findAllComponents(Toggle).find((item) => item.attributes('aria-label')?.includes('url_redaction_enabled'))!
      await toggle.trigger('click')
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      const payload = updateSettings.mock.calls[0][0]
      for (const { key } of requestMutationFields) expect(payload).not.toHaveProperty(key)
      expect(mutationToggle(wrapper, 'gemini_signature_retry_enabled').props('modelValue')).toBe(true)
      wrapper.unmount()
    })

    it('locks every switch while a save is in flight', async () => {
      let finish!: (value: unknown) => void
      updateSettings.mockReturnValueOnce(new Promise((resolve) => { finish = resolve }))
      const wrapper = renderView()
      await flushPromises()
      await mutationToggle(wrapper, 'thinking_budget_retry_enabled').trigger('click')
      await wrapper.get('form').trigger('submit')
      expect(wrapper.get('form').attributes('aria-busy')).toBe('true')
      for (const { key } of requestMutationFields) expect(mutationToggle(wrapper, key).props('disabled')).toBe(true)
      finish({ global: { ...stored, thinking_budget_retry_enabled: true } })
      await flushPromises()
      for (const { key } of requestMutationFields) expect(mutationToggle(wrapper, key).props('disabled')).toBe(false)
      wrapper.unmount()
    })

    it('offers only the switches the server declares and never sends the rest', async () => {
      getSchema.mockResolvedValueOnce(schema.filter(field => field.group !== 'request_mutation' || field.key === 'thinking_budget_retry_enabled'))
      const wrapper = renderView()
      await flushPromises()
      expect(wrapper.findAll('[data-mutation-field]').map(row => row.attributes('data-mutation-field'))).toEqual(['thinking_budget_retry_enabled'])
      expect(wrapper.get('#customization-panel-openai').get('[data-mutation-empty]').text()).toBe('admin.customization.mutation.none')
      expect(wrapper.get('#customization-panel-gemini').find('[data-mutation-empty]').exists()).toBe(true)
      expect(wrapper.get('#customization-panel-claude').find('[data-mutation-empty]').exists()).toBe(false)
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(updateSettings).toHaveBeenCalledWith({ ...policy, ...unchangedAlignment })
      wrapper.unmount()
    })

    it('repairs an invalid stored switch through the field reset endpoint', async () => {
      getSettings.mockResolvedValueOnce({ global: stored, invalid_fields: ['gemini_identity_patch_enabled'] })
      resetField.mockResolvedValueOnce({ global: stored })
      const wrapper = renderView()
      await flushPromises()
      await wrapper.get('[data-reset-field="gemini_identity_patch_enabled"]').trigger('click')
      await flushPromises()
      expect(resetField).toHaveBeenCalledWith('gemini_identity_patch_enabled')
      expect(wrapper.find('[data-reset-field]').exists()).toBe(false)
      expect(updateSettings).not.toHaveBeenCalled()
      wrapper.unmount()
    })

    it('renders no vendor tabs or switches when the settings fail to load', async () => {
      getSettings.mockRejectedValueOnce(new Error('load failed'))
      const wrapper = renderView()
      await flushPromises()
      expect(wrapper.get('[role="alert"]').text()).toContain('admin.customization.loadFailed')
      expect(wrapper.find('[role="tablist"]').exists()).toBe(false)
      expect(wrapper.find('[data-mutation-field]').exists()).toBe(false)
      wrapper.unmount()
    })

    it('fails the whole page when the schema cannot be loaded', async () => {
      getSchema.mockRejectedValueOnce(new Error('schema failed'))
      const wrapper = renderView()
      await flushPromises()
      expect(wrapper.find('form').exists()).toBe(false)
      expect(showError).toHaveBeenCalledOnce()
      expect(wrapper.find('[data-testid="customization-retry"]').exists()).toBe(true)
      wrapper.unmount()
    })

    it('shows provider-scoped alignment fields under their own vendor', async () => {
      getSchema.mockResolvedValueOnce(schema.map(field => field.key === 'request_id_mode' ? { ...field, provider: 'openai' } : field))
      const wrapper = renderView()
      await flushPromises()
      expect(wrapper.get('#customization-panel-openai').findAll('[data-field]').map(row => row.attributes('data-field'))).toEqual(['request_id_mode'])
      expect(wrapper.get('#customization-panel-claude').find('[data-field="request_id_mode"]').exists()).toBe(false)
      expect(wrapper.get('#customization-panel-gemini').find('[data-field]').exists()).toBe(false)
      wrapper.unmount()
    })

    it('treats schema fields without a provider as Claude settings', async () => {
      getSchema.mockResolvedValueOnce(schema.map(({ provider: _provider, ...field }) => field))
      const wrapper = renderView()
      await flushPromises()
      expect(wrapper.get('#customization-panel-claude').findAll('[data-field]')).toHaveLength(alignmentFields.length)
      expect(wrapper.findAll('[data-mutation-field]')).toHaveLength(requestMutationFields.length)
      wrapper.unmount()
    })
  })
})
