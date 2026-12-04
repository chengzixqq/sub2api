import { beforeEach, expect, it, vi } from 'vitest'
import Tab from '../SettingsTab.vue'
import { flushPromises } from '@vue/test-utils'
import { getConfig, updateConfig } from '@/api/admin/riskCenter'
import { mountTab, config, legacyConfig, userPolicy } from './fixtures'

vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({
    t: (key: string, params?: Record<string, unknown>) => [key, ...Object.values(params ?? {})].join(' '),
    te: () => true,
  }),
}))

vi.mock('@/api/admin/riskCenter', () => ({ getConfig: vi.fn(), updateConfig: vi.fn() }))
vi.mock('@/api/admin/groups', () => ({ getAllIncludingInactive: vi.fn().mockResolvedValue([]) }))
vi.mock('@/api/admin/users', () => ({ getById: vi.fn().mockRejectedValue(new Error('missing')), list: vi.fn() }))

beforeEach(() => {
  vi.resetAllMocks()
  vi.mocked(getConfig).mockResolvedValue(config)
  vi.mocked(updateConfig).mockImplementation(async value => value)
})

async function mountSettings() {
  const wrapper = mountTab(Tab)
  await flushPromises()
  return wrapper
}

it.each([
  ['block_durations_minutes', '0'],
  ['block_durations_minutes', '10081'],
  ['block_durations_minutes', '1.5'],
  ['disable_after_strikes', '0'],
  ['disable_after_strikes', '101'],
  ['disable_after_strikes', '1.5'],
  ['disable_minutes', '366'],
  ['count_window_minutes', '0'],
  ['count_window_minutes', '366'],
])('rejects invalid %s before sending a request', async (field, value) => {
  const wrapper = await mountSettings()
  await wrapper.findAll(`[name="${field}"]`)[0].setValue(value)
  await wrapper.get('form').trigger('submit')
  expect(wrapper.find('[role="alert"]').exists()).toBe(true)
  expect(wrapper.find(`[name="${field}"][aria-invalid="true"]`).exists()).toBe(true)
  expect(updateConfig).not.toHaveBeenCalled()
  wrapper.unmount()
})

it('adds and removes ladder durations and saves all required fields', async () => {
  const wrapper = await mountSettings()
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

it('switches between fixed and ladder and submits exactly one fixed duration', async () => {
  const wrapper = await mountSettings()
  await wrapper.get('[data-test="default-policy"] [value="fixed"]').setValue()
  expect(wrapper.findAll('[name="block_durations_minutes"]')).toHaveLength(1)
  expect(wrapper.find('[data-test="add-duration"]').exists()).toBe(false)
  await wrapper.get('[name="block_durations_minutes"]').setValue('30')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(updateConfig).toHaveBeenLastCalledWith(expect.objectContaining({ block_mode: 'fixed', block_durations_minutes: [30] }))
  await wrapper.get('[data-test="default-policy"] [value="ladder"]').setValue()
  await wrapper.get('[data-test="add-duration"]').trigger('click')
  await wrapper.findAll('[name="block_durations_minutes"]')[1].setValue('90')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(updateConfig).toHaveBeenLastCalledWith(expect.objectContaining({ block_mode: 'ladder', block_durations_minutes: [30, 90] }))
  wrapper.unmount()
})

it('keeps default and user mode radios independent for every valid policy ID', async () => {
  vi.mocked(getConfig).mockResolvedValue({ ...config, user_policies: [{ ...userPolicy, id: 'default' }] })
  const wrapper = await mountSettings()
  const defaultMode = wrapper.get('[data-test="default-policy"] [value="fixed"]')
  const userMode = wrapper.get('[data-test="user-policy"] [value="fixed"]')
  expect(defaultMode.attributes('name')).not.toBe(userMode.attributes('name'))
  await defaultMode.setValue()
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).toHaveBeenCalledWith(expect.objectContaining({
    block_mode: 'fixed',
    user_policies: [expect.objectContaining({ id: 'default', block_mode: 'fixed' })],
  }))
  wrapper.unmount()
})

it('rejects a malformed fixed rule with more than one duration', async () => {
  vi.mocked(getConfig).mockResolvedValue({ ...config, block_mode: 'fixed' })
  const wrapper = await mountSettings()
  await wrapper.get('form').trigger('submit')
  expect(wrapper.text()).toContain('admin.riskCenter.settings.invalidFixedDuration')
  expect(updateConfig).not.toHaveBeenCalled()
  wrapper.unmount()
})

it('retains and submits disable values while escalation is off', async () => {
  const wrapper = await mountSettings()
  await wrapper.get('[name="disable_after_strikes"]').setValue('9')
  await wrapper.get('[name="disable_minutes"]').setValue('2')
  await wrapper.get('[name="disable_unit"]').setValue('hours')
  await wrapper.get('[name="disable_enabled"]').setValue(false)
  expect(wrapper.find('[name="disable_after_strikes"]').exists()).toBe(false)
  expect(wrapper.find('[name="disable_minutes"]').exists()).toBe(false)
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(updateConfig).toHaveBeenCalledWith(expect.objectContaining({ disable_enabled: false, disable_after_strikes: 9, disable_minutes: 120 }))
  await wrapper.get('[name="disable_enabled"]').setValue(true)
  expect((wrapper.get('[name="disable_after_strikes"]').element as HTMLInputElement).value).toBe('9')
  expect((wrapper.get('[name="disable_minutes"]').element as HTMLInputElement).value).toBe('2')
  wrapper.unmount()
})

it('validates hidden disable values as well', async () => {
  vi.mocked(getConfig).mockResolvedValue({ ...config, disable_enabled: false, disable_minutes: 0 })
  const wrapper = await mountSettings()
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).not.toHaveBeenCalled()
  expect(wrapper.find('[role="alert"]').exists()).toBe(true)
  wrapper.unmount()
})

it.each([
  [1440, '1', 'days'],
  [120, '2', 'hours'],
  [90, '90', 'minutes'],
])('displays %s minutes in the largest exact unit and converts on submit', async (minutes, value, unit) => {
  vi.mocked(getConfig).mockResolvedValue({ ...config, disable_minutes: minutes, count_window_minutes: minutes })
  const wrapper = await mountSettings()
  expect((wrapper.get('[name="disable_minutes"]').element as HTMLInputElement).value).toBe(value)
  expect((wrapper.get('[name="disable_unit"]').element as HTMLSelectElement).value).toBe(unit)
  expect((wrapper.get('[name="count_window_minutes"]').element as HTMLInputElement).value).toBe(value)
  expect((wrapper.get('[name="count_window_unit"]').element as HTMLSelectElement).value).toBe(unit)
  await wrapper.get('[name="disable_minutes"]').setValue('2')
  await wrapper.get('[name="disable_unit"]').setValue('days')
  await wrapper.get('[name="count_window_minutes"]').setValue('3')
  await wrapper.get('[name="count_window_unit"]').setValue('hours')
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).toHaveBeenCalledWith(expect.objectContaining({ disable_minutes: 2880, count_window_minutes: 180 }))
  wrapper.unmount()
})

it('reads legacy hours and defaults missing new fields, without submitting legacy hours', async () => {
  vi.mocked(getConfig).mockResolvedValue(legacyConfig)
  const wrapper = await mountSettings()
  expect((wrapper.get('[name="disable_minutes"]').element as HTMLInputElement).value).toBe('1')
  expect((wrapper.get('[name="disable_unit"]').element as HTMLSelectElement).value).toBe('days')
  expect((wrapper.get('[name="count_window_minutes"]').element as HTMLInputElement).value).toBe('2')
  expect((wrapper.get('[name="count_window_unit"]').element as HTMLSelectElement).value).toBe('hours')
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).toHaveBeenCalledWith({ ...config, count_window_minutes: 120 })
  wrapper.unmount()
})

it('adds independent rules copied from current defaults and preserves stable IDs after removal', async () => {
  const wrapper = await mountSettings()
  await wrapper.get('[name="block_scope"]').setValue('all')
  await wrapper.get('[name="disable_enabled"]').setValue(false)
  await wrapper.get('[data-test="add-policy"]').trigger('click')
  await wrapper.get('[data-test="add-policy"]').trigger('click')
  const cards = wrapper.findAll('[data-test="user-policy"]')
  await cards[0].getComponent({ name: 'EntityMultiPicker' }).vm.$emit('update:modelValue', [9011])
  await cards[1].getComponent({ name: 'EntityMultiPicker' }).vm.$emit('update:modelValue', [9012, 9013])
  await cards[1].get('[name="policy_name"]').setValue('Named policy')
  await cards[0].findAll('[name="block_durations_minutes"]')[0].setValue('99')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  const policies = vi.mocked(updateConfig).mock.calls[0][0].user_policies
  expect(policies).toEqual([
    expect.objectContaining({ id: expect.stringMatching(/^[A-Za-z0-9_-]{1,64}$/), name: '', user_ids: [9011], block_scope: 'all', disable_enabled: false, block_durations_minutes: [99, 10] }),
    expect.objectContaining({ name: 'Named policy', user_ids: [9012, 9013], block_scope: 'all', disable_enabled: false, block_durations_minutes: [5, 10] }),
  ])
  expect(policies[0].id).not.toBe(policies[1].id)
  expect(vi.mocked(updateConfig).mock.calls[0][0].block_durations_minutes).toEqual([5, 10])
  await wrapper.findAll('[data-test="remove-policy"]')[0].trigger('click')
  await wrapper.get('form').trigger('submit')
  expect(vi.mocked(updateConfig).mock.calls[1][0].user_policies).toEqual([policies[1]])
  wrapper.unmount()
})

it.each(['duplicate', 'exempt'])('marks %s user conflicts and prevents saving', async conflict => {
  vi.mocked(getConfig).mockResolvedValue({
    ...config,
    exempt_user_ids: conflict === 'exempt' ? [7] : [],
    user_policies: conflict === 'duplicate' ? [userPolicy, { ...userPolicy, id: 'p-second' }] : [userPolicy],
  })
  const wrapper = await mountSettings()
  const invalidPicker = wrapper.get('[data-test="user-policy"] [data-test="policy-users"]')
  expect(invalidPicker.attributes('aria-invalid')).toBe('true')
  expect(invalidPicker.classes()).toContain('border-red-500')
  await wrapper.get('form').trigger('submit')
  expect(wrapper.get('[data-test="user-conflict"]').text()).toContain('7')
  expect(updateConfig).not.toHaveBeenCalled()
  if (conflict === 'exempt') {
    await wrapper.get('[data-test="exempt-users"]').getComponent({ name: 'EntityMultiPicker' }).vm.$emit('update:modelValue', [])
  } else {
    await wrapper.findAll('[data-test="remove-policy"]')[1].trigger('click')
  }
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).toHaveBeenCalledTimes(1)
  wrapper.unmount()
})

it('requires users and validates numeric fields inside user rules', async () => {
  const wrapper = await mountSettings()
  await wrapper.get('[data-test="add-policy"]').trigger('click')
  const card = wrapper.get('[data-test="user-policy"]')
  await card.get('[name="disable_minutes"]').setValue('366')
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).not.toHaveBeenCalled()
  expect(card.get('[name="disable_minutes"]').attributes('aria-invalid')).toBe('true')
  expect(wrapper.text()).toContain('admin.riskCenter.settings.invalidPolicyUsers')
  wrapper.unmount()
})

it('enforces rule, duration and user limits', async () => {
  vi.mocked(getConfig).mockResolvedValue({
    ...config, block_durations_minutes: Array(20).fill(1),
    user_policies: Array.from({ length: 50 }, (_, i) => ({ ...userPolicy, id: `p${i}`, user_ids: [i + 1] })),
  })
  const wrapper = await mountSettings()
  expect(wrapper.get('[data-test="add-policy"]').attributes('disabled')).toBeDefined()
  expect(wrapper.get('[data-test="add-duration"]').attributes('disabled')).toBeDefined()
  await wrapper.findAll('[data-test="user-policy"]')[0].getComponent({ name: 'EntityMultiPicker' }).vm.$emit('update:modelValue', [1, 1])
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).not.toHaveBeenCalled()
  wrapper.unmount()
})

it('hides the group picker for all and clears its IDs in the payload', async () => {
  const wrapper = await mountSettings()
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
  const wrapper = await mountSettings()
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(wrapper.get('[role="alert"]').text()).toContain('group 9 does not exist')
  wrapper.unmount()
})

it('can add user policies when randomUUID is unavailable', async () => {
  vi.stubGlobal('crypto', {})
  try {
    const wrapper = await mountSettings()
    await wrapper.get('[data-test="add-policy"]').trigger('click')
    const card = wrapper.get('[data-test="user-policy"]')
    await card.getComponent({ name: 'EntityMultiPicker' }).vm.$emit('update:modelValue', [21])
    await wrapper.get('form').trigger('submit')
    expect(vi.mocked(updateConfig).mock.calls[0][0].user_policies[0].id).toMatch(/^[A-Za-z0-9_-]{1,64}$/)
    wrapper.unmount()
  } finally {
    vi.unstubAllGlobals()
  }
})

it('prefers minute values when the response also includes legacy hours', async () => {
  vi.mocked(getConfig).mockResolvedValue({ ...config, disable_minutes: 90, count_window_minutes: 120, disable_hours: 2, count_window_hours: 24 })
  const wrapper = await mountSettings()
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).toHaveBeenCalledWith({ ...config, disable_minutes: 90, count_window_minutes: 120 })
  wrapper.unmount()
})

it.each([
  { ...userPolicy, id: 'bad.id' },
  { ...userPolicy, name: 'a'.repeat(65) },
  { ...userPolicy, user_ids: [0] },
  { ...userPolicy, user_ids: [1.5] },
  { ...userPolicy, user_ids: Array.from({ length: 1001 }, (_, i) => i + 1) },
])('rejects an invalid user policy %#', async policy => {
  vi.mocked(getConfig).mockResolvedValue({ ...config, user_policies: [policy] })
  const wrapper = await mountSettings()
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).not.toHaveBeenCalled()
  expect(wrapper.find('[role="alert"]').exists()).toBe(true)
  wrapper.unmount()
})

it.each([
  [0, []],
  [51, ['admin.riskCenter.settings.policyLimit']],
])('validates a response containing %s user policies', async (length, messages) => {
  vi.mocked(getConfig).mockResolvedValue({ ...config, user_policies: Array.from({ length }, (_, i) => ({ ...userPolicy, id: `p${i}`, user_ids: [i + 1] })) })
  const wrapper = await mountSettings()
  await wrapper.get('form').trigger('submit')
  if (length === 0) expect(updateConfig).toHaveBeenCalledTimes(1)
  else {
    expect(updateConfig).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain(messages[0])
  }
  wrapper.unmount()
})

it('accepts the inclusive upper bounds for all rule numbers', async () => {
  vi.mocked(getConfig).mockResolvedValue({ ...config, block_durations_minutes: [10080], disable_after_strikes: 100, disable_minutes: 525600, count_window_minutes: 525600 })
  const wrapper = await mountSettings()
  await wrapper.get('form').trigger('submit')
  expect(updateConfig).toHaveBeenCalledWith({ ...config, block_durations_minutes: [10080], disable_after_strikes: 100, disable_minutes: 525600, count_window_minutes: 525600 })
  wrapper.unmount()
})
