import { expect, it, vi } from 'vitest'
import Tab from '../PenaltyHistoryTab.vue'
import { flushPromises } from '@vue/test-utils'
import { listPenalties } from '@/api/admin/riskCenter'
import { mountTab, pageOf, penalty } from './fixtures'


vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, te: () => true }),
}))

vi.mock('@/api/admin/riskCenter', () => ({ listPenalties: vi.fn() }))

it('uses applied filters on every page and resets to page one when applying changes', async () => {
  vi.mocked(listPenalties).mockResolvedValue(pageOf([penalty], 41))
  const wrapper = mountTab(Tab)
  await flushPromises()
  expect(listPenalties).toHaveBeenLastCalledWith({ state: 'all', page: 1, page_size: 20 }, expect.any(AbortSignal))
  await wrapper.get('[name="kind"]').setValue('disable')
  await wrapper.get('[name="user_id"]').setValue('7')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  expect(listPenalties).toHaveBeenLastCalledWith({ state: 'all', kind: 'disable', user_id: 7, page: 1, page_size: 20 }, expect.any(AbortSignal))
  await wrapper.get('[name="user_id"]').setValue('8')
  await wrapper.get('[aria-label="pagination.next"]').trigger('click')
  await flushPromises()
  expect(listPenalties).toHaveBeenLastCalledWith({ state: 'all', kind: 'disable', user_id: 7, page: 2, page_size: 20 }, expect.any(AbortSignal))
  await wrapper.get('form').trigger('submit')
  expect(listPenalties).toHaveBeenLastCalledWith({ state: 'all', kind: 'disable', user_id: 8, page: 1, page_size: 20 }, expect.any(AbortSignal))
  expect(wrapper.find('[data-test="lift"]').exists()).toBe(false)
  wrapper.unmount()
})
