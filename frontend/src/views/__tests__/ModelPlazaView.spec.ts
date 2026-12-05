import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'
import { expect, it, vi } from 'vitest'
import { getModelPlaza, type ModelPlazaResponse } from '@/api/modelPlaza'
import ModelPlazaView from '../ModelPlazaView.vue'

const auth = reactive({ isAuthenticated: true, user: { id: 7 } as { id: number } | null })
vi.mock('@/api/modelPlaza', () => ({ getModelPlaza: vi.fn() }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ fetchPublicSettings: vi.fn() }) }))
vi.mock('vue-router', async (load) => ({
  ...await load<typeof import('vue-router')>(),
  useRoute: () => ({ query: {} })
}))
vi.mock('vue-i18n', async (load) => ({
  ...await load<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key })
}))

it('discards a late personalized catalogue after the viewer logs out', async () => {
  let finishPersonal!: (data: ModelPlazaResponse) => void
  vi.mocked(getModelPlaza)
    .mockImplementationOnce(() => new Promise(resolve => { finishPersonal = resolve }))
    .mockResolvedValueOnce({ description: 'Public prices', groups: [] })
  const wrapper = mount(ModelPlazaView, { global: { stubs: { PlazaNavBar: true, AppLayout: true, PlazaFilterBar: true } } })
  try {
    auth.isAuthenticated = false
    auth.user = null
    await flushPromises()
    finishPersonal({ description: 'Private prices', groups: [] })
    await flushPromises()
    expect(wrapper.text()).toContain('Public prices')
    expect(wrapper.text()).not.toContain('Private prices')
  } finally {
    wrapper.unmount()
  }
})
