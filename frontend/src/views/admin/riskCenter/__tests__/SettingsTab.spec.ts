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
vi.mock('@/api/admin/groups', () => ({ getAllIncludingInactive: vi.fn().mockResolvedValue([]) }))
vi.mock('@/api/admin/users', () => ({ getById: vi.fn().mockRejectedValue(new Error('missing')), list: vi.fn() }))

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
  await wrapper.get('[value="include"]').setValue()
  expect(wrapper.find('[data-test="group-picker"]').exists()).toBe(true)
  await wrapper.getComponent({ name: 'EntityMultiPicker' }).vm.$emit('update:modelValue', [3])
  await wrapper.findAllComponents({ name: 'EntityMultiPicker' })[1].vm.$emit('update:modelValue', [1, 2])
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(updateConfig).toHaveBeenCalledWith({
    ...config, block_scope: 'all', block_durations_minutes: [5, 60],
    categories: { ...config.categories, unknown: false }, group_mode: 'include', group_ids: [3], exempt_user_ids: [1, 2],
  })
  expect(wrapper.get('[role="status"]').text()).toBe('common.saveSuccess')
  wrapper.unmount()
})

it('hides group picker for all and clears its IDs in the payload', async () => {
  const wrapper = mountTab(Tab)
  await flushPromises()
  await wrapper.get('[value="exclude"]').setValue()
  expect(wrapper.find('[data-test="group-picker"]').exists()).toBe(true)
  await wrapper.getComponent({ name: 'EntityMultiPicker' }).vm.$emit('update:modelValue', [1])
  await wrapper.get('[name="group_mode"][value="all"]').setValue()
  expect(wrapper.find('[data-test="group-picker"]').exists()).toBe(false)
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).toHaveBeenCalledWith(expect.objectContaining({ group_mode: 'all', group_ids: [] }))
  wrapper.unmount()
})

it('shows the server validation message when saving fails', async () => {
  vi.mocked(updateConfig).mockRejectedValue({ response: { status: 400, data: { code: 400, message: 'group_ids: group 9 does not exist' } } })
  const wrapper = mountTab(Tab)
  await flushPromises()
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(wrapper.get('[role="alert"]').text()).toContain('group 9 does not exist')
  wrapper.unmount()
})
