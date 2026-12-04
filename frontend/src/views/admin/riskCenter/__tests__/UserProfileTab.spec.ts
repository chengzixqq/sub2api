import { beforeEach, expect, it, vi } from 'vitest'
import Tab from '../UserProfileTab.vue'
import { flushPromises } from '@vue/test-utils'
import { getProfile, resetStrikes } from '@/api/admin/riskCenter'
import { mountTab, profile, userPolicy } from './fixtures'


vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string, params?: Record<string, unknown>) => [key, ...Object.values(params ?? {})].join(' '), te: () => true }),
}))

vi.mock('@/api/admin/riskCenter', () => ({ getProfile: vi.fn(), resetStrikes: vi.fn() }))

beforeEach(() => vi.clearAllMocks())

it('loads the selected user and displays their next action, history and moderation summary', async () => {
  vi.mocked(getProfile).mockResolvedValue(profile)
  const wrapper = mountTab(Tab, { props: { userId: 7 } })
  await flushPromises()
  expect(getProfile).toHaveBeenCalledWith(7, expect.any(AbortSignal))
  expect(wrapper.get('[data-test="profile-strikes"]').text()).toBe('2')
  expect(wrapper.get('[data-test="profile-next-action"]').text()).toContain('admin.riskCenter.profile.nextBlock')
  expect(wrapper.get('[data-test="profile-active"]').text()).toContain('Test channel')
  expect(wrapper.get('[data-test="profile-events"]').text()).toContain('test-model')
  expect(wrapper.get('[data-test="profile-history"]').text()).toContain('Test channel')
  expect(wrapper.get('[data-test="moderation-flagged"]').text()).toBe('3')
  expect(wrapper.get('[data-test="content-moderation-link"]').attributes('to')).toBe('/admin/risk-control')
  wrapper.unmount()
})

it('prompts for a user until a valid ID is submitted', async () => {
  const wrapper = mountTab(Tab, { props: { userId: null } })
  expect(wrapper.text()).toContain('admin.riskCenter.profile.selectUser')
  expect(getProfile).not.toHaveBeenCalled()
  await wrapper.get('[name="user_id"]').setValue('42')
  await wrapper.get('form').trigger('submit')
  expect(wrapper.emitted('selectUser')).toEqual([[42]])
  wrapper.unmount()
})

it('accepts an empty note to reset strikes from a profile without active penalties and reloads the profile', async () => {
  const currentProfile = { ...profile, active_penalties: [] }
  const reset = { current_strikes: 0 as const, strike_reset_at: null }
  vi.mocked(getProfile)
    .mockResolvedValueOnce(currentProfile)
    .mockResolvedValueOnce({ ...currentProfile, ...reset })
  vi.mocked(resetStrikes).mockResolvedValue(reset)
  const wrapper = mountTab(Tab, { props: { userId: 7 } })
  await flushPromises()

  await wrapper.get('[data-test="reset-strikes"]').trigger('click')
  const dialog = wrapper.get('[role="dialog"]')
  const submit = dialog.get('[data-test="confirm-note"]')
  expect(submit.attributes('disabled')).toBeUndefined()
  await dialog.get('textarea').setValue('   ')
  expect(submit.attributes('disabled')).toBeUndefined()
  expect(resetStrikes).not.toHaveBeenCalled()

  await submit.trigger('click')
  await flushPromises()

  expect(resetStrikes).toHaveBeenCalledTimes(1)
  expect(resetStrikes).toHaveBeenCalledWith(7, '')
  expect(getProfile).toHaveBeenCalledTimes(2)
  expect(getProfile).toHaveBeenLastCalledWith(7, expect.any(AbortSignal))
  expect(wrapper.get('[data-test="profile-strikes"]').text()).toBe('0')
  expect(wrapper.find('[role="dialog"]').exists()).toBe(false)
  wrapper.unmount()
})

it.each(['default', 'user', 'exempt'] as const)('displays the effective %s policy', async source => {
  vi.mocked(getProfile).mockResolvedValue({
    ...profile,
    policy: { ...userPolicy, source, id: source === 'user' ? userPolicy.id : null, disable_enabled: true },
  })
  const wrapper = mountTab(Tab, { props: { userId: 7 } })
  await flushPromises()
  const panel = wrapper.get('[data-test="profile-policy"]')
  expect(panel.text()).toContain(source === 'user' ? 'Special policy' : `admin.riskCenter.profile.policySources.${source}`)
  expect(panel.text()).toContain('admin.riskCenter.settings.blockModes.fixed')
  expect(panel.get('[data-test="policy-durations"]').text()).toContain('15')
  expect(panel.get('[data-test="policy-disable"]').text()).toBe('common.yes')
  expect(panel.get('[data-test="policy-disable-threshold"]').text()).toBe('3')
  expect(panel.get('[data-test="policy-disable-duration"]').text()).toContain('90')
  expect(panel.get('[data-test="policy-window"]').text()).toContain('60')
  wrapper.unmount()
})

it('shows a ladder and disabled escalation for an unnamed user policy', async () => {
  vi.mocked(getProfile).mockResolvedValue({
    ...profile,
    policy: { ...userPolicy, source: 'user', name: '', block_mode: 'ladder', block_durations_minutes: [5, 15] },
  })
  const wrapper = mountTab(Tab, { props: { userId: 7 } })
  await flushPromises()
  const panel = wrapper.get('[data-test="profile-policy"]')
  expect(panel.text()).toContain('admin.riskCenter.profile.policySources.user')
  expect(panel.text()).toContain('admin.riskCenter.settings.blockModes.ladder')
  expect(panel.get('[data-test="policy-durations"]').text()).toContain('5, 15')
  expect(panel.get('[data-test="policy-disable"]').text()).toContain('common.no')
  expect(panel.get('[data-test="policy-disable-threshold"]').text()).toBe('3')
  expect(panel.get('[data-test="policy-disable-duration"]').text()).toContain('90')
  wrapper.unmount()
})

it('supports responses without a policy', async () => {
  vi.mocked(getProfile).mockResolvedValue(profile)
  const wrapper = mountTab(Tab, { props: { userId: 7 } })
  await flushPromises()
  expect(wrapper.find('[data-test="profile-policy"]').exists()).toBe(false)
  expect(wrapper.get('[data-test="profile-strikes"]').text()).toBe('2')
  wrapper.unmount()
})

it('uses minute precision for the next API suspension', async () => {
  vi.mocked(getProfile).mockResolvedValue({
    ...profile, next_action: { kind: 'disable', duration_minutes: null, hours: 2 },
    policy: { ...userPolicy, source: 'user', disable_enabled: true },
  })
  const wrapper = mountTab(Tab, { props: { userId: 7 } })
  await flushPromises()
  expect(wrapper.get('[data-test="profile-next-action"]').text()).toContain('90')
  expect(wrapper.get('[data-test="policy-disable-duration"]').text()).toContain('90')
  wrapper.unmount()
})

it.each([
  { duration_minutes: null, hours: 2, expected: 120 },
  { duration_minutes: 90, hours: 2, expected: 90 },
])('displays suspension durations without a policy from $duration_minutes minutes and $hours hours', async ({ duration_minutes, hours, expected }) => {
  vi.mocked(getProfile).mockResolvedValue({ ...profile, next_action: { kind: 'disable', duration_minutes, hours } })
  const wrapper = mountTab(Tab, { props: { userId: 7 } })
  await flushPromises()
  expect(wrapper.get('[data-test="profile-next-action"]').text()).toBe(`admin.riskCenter.profile.nextDisable ${expected}`)
  wrapper.unmount()
})
