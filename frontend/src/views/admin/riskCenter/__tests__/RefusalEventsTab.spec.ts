import { expect, it, vi } from 'vitest'
import Tab from '../RefusalEventsTab.vue'
import { flushPromises } from '@vue/test-utils'
import { listEvents } from '@/api/admin/riskCenter'
import { loadLocaleMessages } from '@/i18n'
import { mountTab, pageOf, refusal } from './fixtures'


vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, te: () => true }),
}))

vi.mock('@/api/admin/riskCenter', () => ({ listEvents: vi.fn() }))

it('passes event filters and UTC date bounds to each requested page', async () => {
  vi.mocked(listEvents).mockResolvedValue(pageOf([refusal], 25))
  const wrapper = mountTab(Tab)
  await flushPromises()
  await wrapper.get('[name="category"]').setValue('unknown')
  await wrapper.get('[name="user_id"]').setValue('7')
  await wrapper.get('[name="group_id"]').setValue('3')
  await wrapper.get('[name="channel_id"]').setValue('4')
  await wrapper.get('[name="from"]').setValue('2026-01-01T10:00')
  await wrapper.get('[name="to"]').setValue('2026-01-02T18:00')
  await wrapper.get('form').trigger('submit')
  await flushPromises()
  await wrapper.get('[aria-label="pagination.next"]').trigger('click')
  expect(listEvents).toHaveBeenLastCalledWith({
    page: 2, page_size: 20, user_id: 7, group_id: 3, channel_id: 4, category: 'unknown',
    from: new Date(2026, 0, 1, 10).toISOString(),
    to: new Date(2026, 0, 2, 18).toISOString(),
  }, expect.any(AbortSignal))
  wrapper.unmount()
})

it('opens refusal details with the reason the event was not counted', async () => {
  vi.mocked(listEvents).mockResolvedValue(pageOf([refusal]))
  const wrapper = mountTab(Tab)
  await flushPromises()
  await wrapper.get('[data-test="event-details"]').trigger('click')
  const drawer = wrapper.get('[role="dialog"]')
  expect(drawer.text()).toContain('test-request')
  expect(drawer.text()).toContain('Example explanation')
  expect(drawer.text()).toContain('192.0.2.1')
  expect(drawer.text()).toContain('Test client')
  expect(drawer.text()).toContain('/v1/messages')
  expect(drawer.text()).toContain('admin.riskCenter.reasons.duplicate')
  expect(drawer.text()).toContain('admin.riskCenter.actions.none')
  await loadLocaleMessages('en')
  const copy = vi.fn(() => true)
  const previous = Object.getOwnPropertyDescriptor(document, 'execCommand')
  Object.defineProperty(document, 'execCommand', { configurable: true, value: copy })
  try {
    await drawer.get('[data-test="copy-request-id"]').trigger('click')
    expect(copy).toHaveBeenCalledWith('copy')
  } finally {
    if (previous) Object.defineProperty(document, 'execCommand', previous)
    else Reflect.deleteProperty(document, 'execCommand')
    wrapper.unmount()
  }
})
