import { beforeEach, expect, it, vi } from 'vitest'
import Tab from '../SettingsTab.vue'
import { flushPromises } from '@vue/test-utils'
import { getConfig, updateConfig } from '@/api/admin/riskCenter'
import { mountTab, config } from './fixtures'


vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, te: () => true }),
}))

vi.mock('@/api/admin/riskCenter', () => ({ getConfig: vi.fn(), updateConfig: vi.fn() }))

beforeEach(() => {
  vi.resetAllMocks()
  vi.mocked(getConfig).mockResolvedValue(config)
  vi.mocked(updateConfig).mockImplementation(async (value) => value)
})

it.each([
  ['block_durations_minutes', '10081'],
  ['disable_after_strikes', '0'],
  ['disable_after_strikes', '1.5'],
  ['disable_hours', '8761'],
  ['count_window_hours', '0'],
  ['exempt_user_ids', '7, bad'],
])('rejects invalid %s before sending a request', async (field, value) => {
  const wrapper = mountTab(Tab)
  await flushPromises()
  await wrapper.findAll(`[name="${field}"]`)[0].setValue(value)
  await wrapper.get('form').trigger('submit')
  expect(wrapper.find('[role="alert"]').exists()).toBe(true)
  expect(updateConfig).not.toHaveBeenCalled()
  wrapper.unmount()
})

it('adds and removes durations and saves the complete validated config', async () => {
  const wrapper = mountTab(Tab)
  await flushPromises()
  await wrapper.get('[data-test="add-duration"]').trigger('click')
  await wrapper.findAll('[name="block_durations_minutes"]')[2].setValue('60')
  await wrapper.findAll('[data-test="remove-duration"]')[1].trigger('click')
  await wrapper.get('[name="block_scope"]').setValue('all')
  await wrapper.get('[name="category_unknown"]').setValue(false)
  await wrapper.get('[name="exempt_user_ids"]').setValue('7, 42')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(updateConfig).toHaveBeenCalledWith({
    ...config, block_scope: 'all', block_durations_minutes: [5, 60],
    categories: { ...config.categories, unknown: false }, exempt_user_ids: [7, 42],
  })
  expect(wrapper.get('[role="status"]').text()).toBe('common.saveSuccess')
  wrapper.unmount()
})
