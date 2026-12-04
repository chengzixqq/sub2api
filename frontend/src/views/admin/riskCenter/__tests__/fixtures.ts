import { mount, type MountingOptions } from '@vue/test-utils'
import { createPinia } from 'pinia'
import type { Component } from 'vue'
import type { PaginatedResponse } from '@/types'
import type { Penalty, RefusalEvent, RefusalPenaltyConfig, RefusalPenaltyConfigResponse, RiskOverview, RiskUserProfile } from '@/types/riskCenter'

export function mountTab(component: Component, options: MountingOptions<Record<string, unknown>> = {}) {
  return mount(component, {
    ...options,
    global: { plugins: [createPinia()], renderStubDefaultSlot: true, stubs: { RouterLink: true, teleport: true, TrendLineChart: true } },
  })
}

export function pageOf<T>(items: T[], total = items.length): PaginatedResponse<T> {
  return { items, total, page: 1, page_size: 20, pages: Math.ceil(total / 20) }
}

export const penalty: Penalty = {
  id: 12, user_id: 7, user_email: 'member@example.test', username: 'member',
  kind: 'block', scope_type: 'channel', scope_id: 3, scope_name: 'Test channel',
  strike_no: 2, starts_at: '2026-01-02T00:00:00Z', ends_at: '2099-01-02T00:00:00Z',
  lifted_at: null, lifted_by: null, lifted_by_email: null, lift_note: null,
  status: 'active', trigger_event_id: 5, trigger_category: 'unknown',
}

export const refusal: RefusalEvent = {
  id: 5, created_at: '2026-01-02T00:00:00Z', user_id: 7, user_email: 'member@example.test', username: 'member',
  api_key_id: 12, api_key_name: 'Test key', group_id: 3, group_name: 'Test group',
  channel_id: 4, channel_name: 'Test channel', platform: 'anthropic', account_id: 2,
  model: 'test-model', request_id: 'test-request', category: 'unknown', explanation: 'Example explanation',
  inbound_endpoint: '/v1/messages', client_ip: '192.0.2.1', user_agent: 'Test client',
  counted: false, strike_no: null, action: 'none', penalty_id: null, not_counted_reason: 'duplicate',
}

export const overview: RiskOverview = {
  range: '24h', active_blocks: 2, active_disables: 1, refusals_total: 5, counted_total: 3,
  by_category: [{ category: 'unknown', count: 5 }],
  trend: [{ bucket_start: refusal.created_at, by_category: { unknown: 5 } }],
  top_users: [{ user_id: 7, email: 'member@example.test', username: 'member', refusals: 5, current_strikes: 2, active_penalty: null }],
}

export const profile: RiskUserProfile = {
  user: { id: 7, email: 'member@example.test', username: 'member', status: 'active', role: 'user' },
  current_strikes: 2, window_hours: 24, strike_reset_at: null,
  next_action: { kind: 'block', duration_minutes: 15, hours: null },
  active_penalties: [penalty], recent_events: [refusal], penalty_history: [penalty],
  content_moderation: { flagged_count_window: 3, auto_banned: false, recent_flagged: [] },
}

export const config: RefusalPenaltyConfig = {
  enabled: true, group_mode: 'all', group_ids: [], block_scope: 'channel', block_durations_minutes: [5, 10],
  block_mode: 'ladder', disable_enabled: true, disable_after_strikes: 5,
  disable_minutes: 1440, count_window_minutes: 1440, user_policies: [],
  categories: { frontier_llm: true, reasoning_extraction: true, cyber: true, bio: true, general_harms: true, unknown: true },
  exempt_user_ids: [],
}

export const userPolicy = {
  id: 'p-test', name: 'Special policy', user_ids: [7],
  block_scope: 'all' as const, block_mode: 'fixed' as const, block_durations_minutes: [15],
  disable_enabled: false, disable_after_strikes: 3, disable_minutes: 90, count_window_minutes: 60,
}

export const legacyConfig: RefusalPenaltyConfigResponse = {
  enabled: true, group_mode: 'all', group_ids: [], block_scope: 'channel', block_durations_minutes: [5, 10],
  disable_after_strikes: 5, disable_hours: 24, count_window_hours: 2,
  categories: { ...config.categories }, exempt_user_ids: [],
}
