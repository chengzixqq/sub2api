import { expect, it, vi } from 'vitest'
import Tab from '../OverviewTab.vue'
import { flushPromises } from '@vue/test-utils'
import { getOverview } from '@/api/admin/riskCenter'
import { mountTab, overview } from './fixtures'


vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, te: () => true }),
}))

vi.mock('@/api/admin/riskCenter', () => ({ getOverview: vi.fn() }))

it('shows current counts and changes the requested trend range', async () => {
  vi.mocked(getOverview).mockResolvedValue(overview)
  const wrapper = mountTab(Tab)
  await flushPromises()
  expect(wrapper.get('[data-test="active-blocks"]').text()).toBe('2')
  expect(wrapper.get('[data-test="active-disables"]').text()).toBe('1')
  expect(wrapper.text()).toContain('member@example.test')
  expect(wrapper.get('trend-line-chart-stub').attributes('aria-label')).toBe('admin.riskCenter.overview.trend')
  await wrapper.get('[data-test="range"]').setValue('7d')
  expect(getOverview).toHaveBeenLastCalledWith('7d', expect.any(AbortSignal))
  wrapper.unmount()
})

it('distinguishes a failed request from an empty ranking and lets the user retry', async () => {
  vi.mocked(getOverview).mockRejectedValueOnce(new Error('offline')).mockResolvedValue({
    ...overview, by_category: [], trend: [], top_users: [],
  })
  const wrapper = mountTab(Tab)
  await flushPromises()
  expect(wrapper.get('[role="alert"]').text()).toContain('admin.riskCenter.loadFailed')
  await wrapper.get('[role="alert"] button').trigger('click')
  await flushPromises()
  expect(wrapper.find('[role="alert"]').exists()).toBe(false)
  expect(wrapper.text()).toContain('admin.riskCenter.overview.noTopUsers')
  wrapper.unmount()
})
