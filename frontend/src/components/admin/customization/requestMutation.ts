import type { CustomizationProvider, RequestMutationKey } from '@/api/admin/settings'
import type { GroupPlatform } from '@/types'

export const customizationProviders: readonly { key: CustomizationProvider; platform: GroupPlatform }[] = [
  { key: 'claude', platform: 'anthropic' },
  { key: 'openai', platform: 'openai' },
  { key: 'gemini', platform: 'gemini' },
]

export type RequestMutationNote = 'off' | 'on' | 'legacy' | 'requires'

export interface RequestMutationField {
  key: RequestMutationKey
  provider: CustomizationProvider
  /** Notes shown under the switch, in order. `requires` names an older setting that must also be on. */
  notes: readonly RequestMutationNote[]
}

const standalone = ['off', 'on', 'legacy'] as const
const dependent = ['off', 'on', 'legacy', 'requires'] as const

/**
 * Rewrites and retries the gateway only performs when an administrator opts in.
 * They are global-only, stay outside presets and default to off.
 */
export const requestMutationFields: readonly RequestMutationField[] = [
  { key: 'thinking_budget_retry_enabled', provider: 'claude', notes: dependent },
  { key: 'openai_rejected_field_retry_enabled', provider: 'openai', notes: standalone },
  { key: 'openai_encrypted_reasoning_retry_enabled', provider: 'openai', notes: standalone },
  { key: 'gemini_signature_cleanup_enabled', provider: 'gemini', notes: dependent },
  { key: 'gemini_signature_retry_enabled', provider: 'gemini', notes: dependent },
  { key: 'gemini_identity_patch_enabled', provider: 'gemini', notes: dependent },
]

export const requestMutationKeys: readonly RequestMutationKey[] = requestMutationFields.map(field => field.key)

export function isCustomizationProvider(value: unknown): value is CustomizationProvider {
  return customizationProviders.some(provider => provider.key === value)
}
