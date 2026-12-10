import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import { createI18n } from 'vue-i18n'
import type { CustomizationProvider } from '@/api/admin/settings'
import enSettings from '@/i18n/locales/en/admin/settings'
import zhSettings from '@/i18n/locales/zh/admin/settings'
import Toggle from '@/components/common/Toggle.vue'
import RequestMutationCard from '../RequestMutationCard.vue'
import { requestMutationFields } from '../requestMutation'

function renderCard(
  provider: CustomizationProvider,
  overrides: Partial<InstanceType<typeof RequestMutationCard>['$props']> = {},
  locale = 'zh',
) {
  const i18n = createI18n({ legacy: false, locale, messages: { zh: { admin: zhSettings }, en: { admin: enSettings } } })
  return mount(RequestMutationCard, {
    props: {
      provider, modelValue: {},
      fields: requestMutationFields.filter(field => field.provider === provider),
      ...overrides,
    },
    global: { plugins: [i18n], stubs: { Icon: true } },
  })
}

describe('RequestMutationCard', () => {
  it('names each Gemini switch and explains off, on and the 0.2.26 behavior', () => {
    const wrapper = renderCard('gemini')
    expect(wrapper.get('h3').text()).toBe('请求改写与重试')
    const rows = wrapper.findAll('[data-mutation-field]')
    expect(rows.map(row => row.get('label').text())).toEqual([
      '换号时清理 thoughtSignature', '签名错误后清理重试', '注入 Antigravity 身份提示词',
    ])
    expect(rows.map(row => row.findAll('dt').map(term => term.text()))).toEqual([
      ['关闭（默认）', '开启', '0.2.26 行为', '生效前提'],
      ['关闭（默认）', '开启', '0.2.26 行为', '生效前提'],
      ['关闭（默认）', '开启', '0.2.26 行为', '生效前提'],
    ])
    for (const row of rows) {
      for (const detail of row.findAll('dd')) expect(detail.text()).not.toBe('')
    }
    wrapper.unmount()
  })

  it('states which older setting a dependent switch still needs', () => {
    const claude = renderCard('claude')
    expect(claude.get('[data-mutation-field="thinking_budget_retry_enabled"] [data-note="requires"] dd').text())
      .toContain('Thinking Budget 整流')
    const gemini = renderCard('gemini')
    for (const key of ['gemini_signature_cleanup_enabled', 'gemini_signature_retry_enabled']) {
      expect(gemini.get(`[data-mutation-field="${key}"] [data-note="requires"] dd`).text()).toContain('Thinking 签名整流')
    }
    expect(gemini.get('[data-mutation-field="gemini_identity_patch_enabled"] [data-note="requires"] dd').text())
      .toContain('enable_identity_patch')
    expect(renderCard('openai').find('[data-note="requires"]').exists()).toBe(false)
  })

  it('shows no prerequisite for a switch that depends on nothing else', () => {
    const wrapper = renderCard('openai')
    expect(wrapper.findAll('[data-mutation-field]').map(row => row.findAll('dt').map(term => term.text()))).toEqual([
      ['关闭（默认）', '开启', '0.2.26 行为'],
      ['关闭（默认）', '开启', '0.2.26 行为'],
    ])
    wrapper.unmount()
  })

  it('labels and describes every switch for assistive technology', () => {
    const wrapper = renderCard('openai')
    for (const row of wrapper.findAll('[data-mutation-field]')) {
      const toggle = row.get('[role="switch"]')
      expect(row.get('label').attributes('for')).toBe(toggle.attributes('id'))
      expect(toggle.attributes('aria-label')).toBe(row.get('label').text())
      expect(row.get(`[id="${toggle.attributes('aria-describedby')}"]`).element.tagName).toBe('DL')
      expect(toggle.attributes('aria-checked')).toBe('false')
    }
    expect(wrapper.get('section').attributes('aria-labelledby')).toBe(wrapper.get('h3').attributes('id'))
    wrapper.unmount()
  })

  it('reflects stored values and reports a change without mutating its input', async () => {
    const modelValue = { openai_rejected_field_retry_enabled: true }
    const wrapper = renderCard('openai', { modelValue })
    const [rejected, encrypted] = wrapper.findAllComponents(Toggle)
    expect(rejected.props('modelValue')).toBe(true)
    expect(encrypted.props('modelValue')).toBe(false)
    await encrypted.trigger('click')
    await rejected.trigger('click')
    expect(wrapper.emitted('change')).toEqual([
      ['openai_encrypted_reasoning_retry_enabled', true],
      ['openai_rejected_field_retry_enabled', false],
    ])
    expect(modelValue).toEqual({ openai_rejected_field_retry_enabled: true })
    wrapper.unmount()
  })

  it('does not report changes while disabled', async () => {
    const wrapper = renderCard('gemini', { disabled: true })
    for (const toggle of wrapper.findAllComponents(Toggle)) {
      expect(toggle.attributes('disabled')).toBeDefined()
      await toggle.trigger('click')
    }
    expect(wrapper.emitted('change')).toBeUndefined()
    wrapper.unmount()
  })

  it('says so when the server offers no switch for the vendor', () => {
    const wrapper = renderCard('openai', { fields: [] })
    expect(wrapper.get('[data-mutation-empty]').text()).toBe('当前服务端没有提供这个厂牌的改写开关。')
    expect(wrapper.find('[role="switch"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it.each([['claude', 2], ['openai', 3], ['gemini', 1]] as const)(
    'discloses the always-on repairs for %s on request', async (provider, count) => {
      const wrapper = renderCard(provider)
      const toggle = wrapper.get('[data-repairs-toggle]')
      expect(toggle.text()).toBe('始终生效的修复')
      expect(toggle.attributes('aria-expanded')).toBe('false')
      expect(toggle.attributes('aria-controls')).toBeUndefined()
      expect(wrapper.find('ul').exists()).toBe(false)
      await toggle.trigger('click')
      expect(toggle.attributes('aria-expanded')).toBe('true')
      const list = wrapper.get(`[id="${toggle.attributes('aria-controls')}"]`)
      expect(list.get('p').text()).toContain('默认生效')
      expect(list.findAll('li')).toHaveLength(count)
      for (const item of list.findAll('li')) expect(item.text()).not.toBe('')
      await toggle.trigger('click')
      expect(wrapper.find('ul').exists()).toBe(false)
      wrapper.unmount()
    })

  it('renders the same structure in English', async () => {
    const wrapper = renderCard('claude', {}, 'en')
    expect(wrapper.get('h3').text()).toBe('Request rewrites and retries')
    expect(wrapper.get('label').text()).toBe('Rewrite and retry on thinking budget errors')
    expect(wrapper.findAll('dt').map(term => term.text())).toEqual(['Off (default)', 'On', 'In 0.2.26', 'Also requires'])
    await wrapper.get('[data-repairs-toggle]').trigger('click')
    expect(wrapper.findAll('li')).toHaveLength(2)
    wrapper.unmount()
  })
})
