export const refusalCategories = [
  'frontier_llm',
  'reasoning_extraction',
  'cyber',
  'bio',
  'general_harms',
  'unknown',
] as const

export const penaltyScopes = ['group', 'channel', 'platform', 'all'] as const

export type RefusalCategory = typeof refusalCategories[number]
export type PenaltyScope = typeof penaltyScopes[number]
export type PenaltyKind = 'block' | 'disable'
export type OverviewRange = '24h' | '7d'

export interface RefusalPenaltyRule {
  block_scope: PenaltyScope
  block_mode: 'fixed' | 'ladder'
  block_durations_minutes: number[]
  disable_enabled: boolean
  disable_after_strikes: number
  disable_minutes: number
  count_window_minutes: number
}

export interface UserRefusalPolicy extends RefusalPenaltyRule {
  id: string
  name?: string
  user_ids: number[]
}

export interface RefusalPenaltyConfig extends RefusalPenaltyRule {
  enabled: boolean
  group_mode: 'all' | 'include' | 'exclude'
  group_ids: number[]
  categories: Record<RefusalCategory, boolean>
  exempt_user_ids: number[]
  user_policies: UserRefusalPolicy[]
}

type NewConfigField = 'block_mode' | 'disable_enabled' | 'disable_minutes' | 'count_window_minutes' | 'user_policies'

export type RefusalPenaltyConfigResponse = Omit<RefusalPenaltyConfig, NewConfigField>
  & Partial<Pick<RefusalPenaltyConfig, NewConfigField>>
  & { disable_hours?: number; count_window_hours?: number }

export interface EffectiveRiskPolicy extends RefusalPenaltyRule {
  source: 'default' | 'user' | 'exempt'
  id: string | null
  name: string | null
}

export interface PenaltyBrief {
  id: number
  kind: PenaltyKind
  scope_type: PenaltyScope
  scope_id: number | null
  scope_name: string | null
  ends_at: string
}

export interface Penalty extends PenaltyBrief {
  user_id: number
  user_email: string
  username: string
  strike_no: number
  starts_at: string
  lifted_at: string | null
  lifted_by: number | null
  lifted_by_email: string | null
  lift_note: string | null
  status: 'active' | 'expired' | 'lifted' | 'overridden'
  trigger_event_id: number | null
  trigger_category: string | null
}

export interface RiskOverview {
  range: OverviewRange
  active_blocks: number
  active_disables: number
  refusals_total: number
  counted_total: number
  by_category: { category: string; count: number }[]
  trend: { bucket_start: string; by_category: Record<string, number> }[]
  top_users: {
    user_id: number
    email: string
    username: string
    refusals: number
    current_strikes: number
    active_penalty: PenaltyBrief | null
  }[]
}

export interface RefusalEvent {
  id: number
  created_at: string
  user_id: number
  user_email: string
  username: string
  api_key_id: number
  api_key_name: string
  group_id: number | null
  group_name: string | null
  channel_id: number | null
  channel_name: string | null
  platform: string
  account_id: number | null
  model: string
  request_id: string
  category: string
  explanation: string | null
  inbound_endpoint: string
  client_ip: string
  user_agent: string
  counted: boolean
  strike_no: number | null
  action: PenaltyKind | 'none'
  penalty_id: number | null
  not_counted_reason: string | null
}

export interface RiskUserProfile {
  user: { id: number; email: string; username: string; status: string; role: string }
  current_strikes: number
  window_hours: number
  strike_reset_at: string | null
  policy?: EffectiveRiskPolicy | null
  next_action: { kind: PenaltyKind; duration_minutes: number | null; hours: number | null }
  active_penalties: Penalty[]
  recent_events: RefusalEvent[]
  penalty_history: Penalty[]
  content_moderation: {
    flagged_count_window: number
    auto_banned: boolean
    recent_flagged: { id: number; created_at: string; category: string | null; action: string | null }[]
  }
}

export interface RiskPageParams {
  page: number
  page_size: number
}

export interface PenaltyFilters {
  state: 'active' | 'all'
  kind?: PenaltyKind
  user_id?: number
}

export interface RefusalEventFilters {
  user_id?: number
  category?: string
  group_id?: number
  channel_id?: number
  from?: string
  to?: string
}
