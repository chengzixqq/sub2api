import { expect, it, vi } from 'vitest'
import {
  getConfig,
  getOverview,
  getProfile,
  liftPenalty,
  listEvents,
  listPenalties,
  resetStrikes,
  updateConfig,
} from '@/api/admin/riskCenter'
import { config, overview, pageOf, penalty, profile, refusal } from './fixtures'

const client = vi.hoisted(() => ({ get: vi.fn(), put: vi.fn(), post: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: client }))

it('uses the risk center read routes with the documented query fields', async () => {
  const signal = new AbortController().signal
  const penalties = pageOf([penalty])
  const events = pageOf([refusal])
  client.get
    .mockResolvedValueOnce({ data: config })
    .mockResolvedValueOnce({ data: overview })
    .mockResolvedValueOnce({ data: penalties })
    .mockResolvedValueOnce({ data: events })
    .mockResolvedValueOnce({ data: profile })

  expect(await getConfig(signal)).toEqual(config)
  expect(await getOverview('24h', signal)).toEqual(overview)
  expect(await listPenalties({ state: 'all', kind: 'block', user_id: 7, page: 1, page_size: 20 }, signal)).toEqual(penalties)
  expect(await listEvents({ category: 'unknown', group_id: 3, channel_id: 4, page: 1, page_size: 20 }, signal)).toEqual(events)
  expect(await getProfile(7, signal)).toEqual(profile)

  expect(client.get.mock.calls).toEqual([
    ['/admin/risk-center/config', { signal }],
    ['/admin/risk-center/overview', { params: { range: '24h' }, signal }],
    ['/admin/risk-center/penalties', { params: { state: 'all', kind: 'block', user_id: 7, page: 1, page_size: 20 }, signal }],
    ['/admin/risk-center/events', { params: { category: 'unknown', group_id: 3, channel_id: 4, page: 1, page_size: 20 }, signal }],
    ['/admin/risk-center/users/7/profile', { signal }],
  ])
})

it('sends the full config and passes write notes in the request body', async () => {
  const reset = { current_strikes: 0, strike_reset_at: null }
  client.put.mockResolvedValue({ data: config })
  client.post.mockResolvedValueOnce({ data: penalty }).mockResolvedValueOnce({ data: reset })

  expect(await updateConfig(config)).toEqual(config)
  expect(await liftPenalty(12, 'Reviewed')).toEqual(penalty)
  expect(await resetStrikes(7, 'Verified')).toEqual(reset)

  expect(client.put).toHaveBeenCalledWith('/admin/risk-center/config', config)
  expect(client.post.mock.calls).toEqual([
    ['/admin/risk-center/penalties/12/lift', { note: 'Reviewed' }],
    ['/admin/risk-center/users/7/reset-strikes', { note: 'Verified' }],
  ])
})
