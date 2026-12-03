import { beforeEach, expect, it, vi } from 'vitest'
import Tab from '../UserProfileTab.vue'
import { flushPromises } from '@vue/test-utils'
import { getProfile, resetStrikes } from '@/api/admin/riskCenter'
import { mountTab, profile } from './fixtures'


vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, te: () => true }),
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

it('requires a note to reset strikes from a profile without active penalties and reloads the profile', async () => {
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
  expect(submit.attributes('disabled')).toBeDefined()
  await dialog.get('textarea').setValue('   ')
  expect(submit.attributes('disabled')).toBeDefined()
  expect(resetStrikes).not.toHaveBeenCalled()

  await dialog.get('textarea').setValue(' Reviewed with support ')
  await submit.trigger('click')
  await flushPromises()

  expect(resetStrikes).toHaveBeenCalledTimes(1)
  expect(resetStrikes).toHaveBeenCalledWith(7, 'Reviewed with support')
  expect(getProfile).toHaveBeenCalledTimes(2)
  expect(getProfile).toHaveBeenLastCalledWith(7, expect.any(AbortSignal))
  expect(wrapper.get('[data-test="profile-strikes"]').text()).toBe('0')
  expect(wrapper.find('[role="dialog"]').exists()).toBe(false)
  wrapper.unmount()
})
