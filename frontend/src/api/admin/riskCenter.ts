import { apiClient } from '../client'
import type { PaginatedResponse } from '@/types'
import type {
  OverviewRange,
  Penalty,
  PenaltyFilters,
  RefusalEvent,
  RefusalEventFilters,
  RefusalPenaltyConfig,
  RefusalPenaltyConfigResponse,
  RiskOverview,
  RiskPageParams,
  RiskUserProfile,
} from '@/types/riskCenter'

const base = '/admin/risk-center'

export async function getConfig(signal?: AbortSignal): Promise<RefusalPenaltyConfigResponse> {
  const { data } = await apiClient.get<RefusalPenaltyConfigResponse>(`${base}/config`, { signal })
  return data
}

export async function updateConfig(config: RefusalPenaltyConfig): Promise<RefusalPenaltyConfigResponse> {
  const { data } = await apiClient.put<RefusalPenaltyConfigResponse>(`${base}/config`, config)
  return data
}

export async function getOverview(range: OverviewRange, signal?: AbortSignal): Promise<RiskOverview> {
  const { data } = await apiClient.get<RiskOverview>(`${base}/overview`, { params: { range }, signal })
  return data
}

export async function listPenalties(
  params: PenaltyFilters & RiskPageParams,
  signal?: AbortSignal,
): Promise<PaginatedResponse<Penalty>> {
  const { data } = await apiClient.get<PaginatedResponse<Penalty>>(`${base}/penalties`, { params, signal })
  return data
}

export async function liftPenalty(id: number, note: string): Promise<Penalty> {
  const { data } = await apiClient.post<Penalty>(`${base}/penalties/${id}/lift`, { note })
  return data
}

export async function listEvents(
  params: RefusalEventFilters & RiskPageParams,
  signal?: AbortSignal,
): Promise<PaginatedResponse<RefusalEvent>> {
  const { data } = await apiClient.get<PaginatedResponse<RefusalEvent>>(`${base}/events`, { params, signal })
  return data
}

export async function getProfile(id: number, signal?: AbortSignal): Promise<RiskUserProfile> {
  const { data } = await apiClient.get<RiskUserProfile>(`${base}/users/${id}/profile`, { signal })
  return data
}

export async function resetStrikes(id: number, note: string): Promise<{ current_strikes: 0; strike_reset_at: string | null }> {
  const { data } = await apiClient.post<{ current_strikes: 0; strike_reset_at: string | null }>(
    `${base}/users/${id}/reset-strikes`,
    { note },
  )
  return data
}
