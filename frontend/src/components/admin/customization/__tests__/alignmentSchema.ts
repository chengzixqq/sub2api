import type { ClaudeCustomizationField, RequestMutationKey } from '@/api/admin/settings'
import { requestMutationFields } from '../requestMutation'

function field(
  key: ClaudeCustomizationField['key'], options: string[], defaultValue: string, official: string,
  risk: ClaudeCustomizationField['risk'], hitStats: boolean, globalOnly = false,
): ClaudeCustomizationField {
  return {
    key, provider: 'claude', group: 'official_alignment', kind: 'enum', options, default: defaultValue,
    official_value: official, risk, hit_stats: hitStats, preset_managed: false,
    global_only: globalOnly, account_overridable: !globalOnly,
  }
}

export const alignmentFields = [
  field('context_management_missing_beta', ['passthrough', 'strip', 'reject'], 'passthrough', 'reject', 'medium', true),
  field('request_id_mode', ['passthrough', 'fill'], 'passthrough', 'fill', 'low', false),
  field('cache_control_limit_mode', ['trim', 'passthrough', 'reject'], 'trim', 'reject', 'medium', true),
  field('unknown_beta_header', ['passthrough', 'reject'], 'passthrough', 'reject', 'high', true),
  field('models_catalog', ['synthetic', 'official'], 'synthetic', 'official', 'none', false, true),
  field('upstream_header_passthrough', ['off', 'on'], 'off', 'on', 'low', false),
  field('thinking_cache_control', ['strip', 'passthrough', 'reject'], 'strip', 'reject', 'medium', true),
  field('bedrock_cc_context_management', ['strip', 'passthrough'], 'strip', 'passthrough', 'medium', false),
]

export const alignmentDefaults = {
  context_management_missing_beta: 'passthrough',
  request_id_mode: 'passthrough',
  cache_control_limit_mode: 'trim',
  unknown_beta_header: 'passthrough',
  models_catalog: 'synthetic',
  upstream_header_passthrough: 'off',
  thinking_cache_control: 'strip',
  bedrock_cc_context_management: 'strip',
} as const

// The six opt-in switches as the server declares them: global-only, outside presets, off by default.
export const mutationSchemaFields: ClaudeCustomizationField[] = requestMutationFields.map(({ key, provider }) => ({
  key, provider, group: 'request_mutation', kind: 'bool', options: null, default: false,
  official_value: false, risk: 'high', hit_stats: false, preset_managed: false,
  global_only: true, account_overridable: false,
}))

export const mutationDefaults = Object.fromEntries(
  requestMutationFields.map(({ key }) => [key, false])
) as Record<RequestMutationKey, boolean>

export const schema = [
  { ...alignmentFields[0], key: 'fallback_policy', group: 'compatibility' },
  ...alignmentFields,
  ...mutationSchemaFields,
]
