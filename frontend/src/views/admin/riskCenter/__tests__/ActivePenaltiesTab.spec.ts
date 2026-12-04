import { beforeEach, expect, it, vi } from 'vitest'
import Tab from '../ActivePenaltiesTab.vue'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { createI18n } from 'vue-i18n'
import { liftPenalty, listPenalties, resetStrikes } from '@/api/admin/riskCenter'
import en from '@/i18n/locales/en'
import zh from '@/i18n/locales/zh'
import type { PenaltyKind } from '@/types/riskCenter'
import { pageOf, penalty } from './fixtures'

vi.mock('@/api/admin/riskCenter', () => ({ listPenalties: vi.fn(), liftPenalty: vi.fn(), resetStrikes: vi.fn() }))

async function mountActive(kind: PenaltyKind = 'block', locale: 'en' | 'zh' = 'en') {
  vi.mocked(listPenalties).mockResolvedValue(pageOf([{ ...penalty, kind }]))
  const wrapper = mount(Tab, {
    global: {
      plugins: [createPinia(), createI18n({ legacy: false, locale, messages: { en, zh } })],
      stubs: { RouterLink: true, teleport: true },
    },
  })
  await flushPromises()
  expect(listPenalties).toHaveBeenLastCalledWith({ state: 'active', page: 1, page_size: 20 }, expect.any(AbortSignal))
  return wrapper
}

it.each([
  ['disable', 'zh', '解除后将恢复 API 请求并清零拒绝计数'],
  ['block', 'zh', '解除后保留当前拒绝计数'],
  ['disable', 'en', 'Lifting this penalty will restore API access and reset the strike count.'],
  ['block', 'en', 'Lifting this penalty will keep the current strike count.'],
] as const)('explains the effect of lifting a %s penalty in %s', async (kind, locale, message) => {
  const wrapper = await mountActive(kind, locale)
  await wrapper.get('[data-test="lift"]').trigger('click')
  expect(wrapper.get('[role="dialog"]').text()).toContain(message)
  wrapper.unmount()
})

it('accepts an optional lift note and reloads active penalties after confirmation', async () => {
  vi.mocked(liftPenalty).mockResolvedValue({ ...penalty, status: 'lifted' })
  const wrapper = await mountActive()
  await wrapper.get('[data-test="lift"]').trigger('click')
  const submit = wrapper.get('[data-test="confirm-note"]')
  expect(submit.attributes('disabled')).toBeUndefined()
  await wrapper.get('textarea').setValue('   ')
  expect(submit.attributes('disabled')).toBeUndefined()
  await wrapper.get('textarea').setValue('a'.repeat(501))
  expect(submit.attributes('disabled')).toBeDefined()
  expect(liftPenalty).not.toHaveBeenCalled()
  await wrapper.get('textarea').setValue(' Reviewed with support ')
  await submit.trigger('click')
  await flushPromises()
  expect(liftPenalty).toHaveBeenCalledWith(12, 'Reviewed with support')
  expect(listPenalties).toHaveBeenCalledTimes(2)
  expect(wrapper.find('[role="dialog"]').exists()).toBe(false)
  wrapper.unmount()
})

it('resets strikes by user ID and keeps the note when the write fails', async () => {
  vi.mocked(resetStrikes).mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce({ current_strikes: 0, strike_reset_at: null })
  const wrapper = await mountActive()
  await wrapper.get('[data-test="reset-strikes"]').trigger('click')
  const submit = wrapper.get('[data-test="confirm-note"]')
  expect(submit.attributes('disabled')).toBeUndefined()
  await wrapper.get('textarea').setValue('Verified duplicate')
  await submit.trigger('click')
  await flushPromises()
  expect(resetStrikes).toHaveBeenCalledWith(7, 'Verified duplicate')
  expect(wrapper.get('[role="alert"]').text()).toBe('Could not apply the action. You can retry.')
  expect((wrapper.get('textarea').element as HTMLTextAreaElement).value).toBe('Verified duplicate')
  await submit.trigger('click')
  await flushPromises()
  expect(wrapper.find('[role="dialog"]').exists()).toBe(false)
  wrapper.unmount()
})

beforeEach(() => vi.clearAllMocks())

it.each(['lift', 'reset-strikes'])('submits an empty note for %s', async action => {
  vi.mocked(liftPenalty).mockResolvedValue({ ...penalty, status: 'lifted' })
  vi.mocked(resetStrikes).mockResolvedValue({ current_strikes: 0, strike_reset_at: null })
  const wrapper = await mountActive('disable', 'zh')
  expect(wrapper.text()).toContain('禁止 API 请求')
  await wrapper.get(`[data-test="${action}"]`).trigger('click')
  expect(wrapper.get('[role="dialog"]').text()).toContain('备注（可选）')
  await wrapper.get('[data-test="confirm-note"]').trigger('click')
  await flushPromises()
  expect(action === 'lift' ? liftPenalty : resetStrikes).toHaveBeenCalledWith(action === 'lift' ? 12 : 7, '')
  wrapper.unmount()
})
