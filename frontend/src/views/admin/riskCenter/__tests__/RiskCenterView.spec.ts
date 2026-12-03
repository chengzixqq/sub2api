import { expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import RiskCenterView from '../RiskCenterView.vue'

vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key }),
}))

it('uses the query to identify one current tab and supports direct links to a user', async () => {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/admin/risk-center', name: 'AdminRiskCenter', component: RiskCenterView }],
  })
  await router.push('/admin/risk-center?tab=profile&user_id=7')
  const wrapper = mount(RiskCenterView, {
    global: {
      plugins: [router],
      renderStubDefaultSlot: true,
      stubs: { AppLayout: true, UserProfileTab: true, OverviewTab: true },
    },
  })

  expect(wrapper.get('user-profile-tab-stub').attributes('userid')).toBe('7')
  expect(wrapper.findAll('[aria-current="page"]').map(link => link.attributes('href')))
    .toEqual(['/admin/risk-center?tab=profile&user_id=7'])

  await wrapper.get('a[href="/admin/risk-center"]').trigger('click')
  await flushPromises()
  expect(wrapper.find('overview-tab-stub').exists()).toBe(true)
  expect(wrapper.findAll('[aria-current="page"]').map(link => link.attributes('href')))
    .toEqual(['/admin/risk-center'])
  wrapper.unmount()
})
