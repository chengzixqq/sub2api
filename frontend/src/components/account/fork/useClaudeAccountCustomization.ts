import { computed, reactive, ref, watch } from 'vue'
import { adminAPI } from '@/api/admin'
import type { AlignmentHitCounts, ClaudeCustomizationField } from '@/api/admin/settings'
import type { Account } from '@/types'

export type ClaudeCustomizationState = 'idle' | 'loading' | 'ready' | 'error'
export type ClaudeOverrides = Record<string, boolean | string | null>

export const claudeBooleanOverrideKeys = [
  'thinking_prefilter_enabled',
  'thinking_signature_retry_enabled',
  'thinking_tool_downgrade_retry_enabled',
  'fingerprint_unification',
  'metadata_passthrough',
  'url_redaction_enabled'
] as const

export function useClaudeAccountCustomization(props: { readonly show: boolean; readonly account: Account | null }) {
  const claudeOverrides = reactive<ClaudeOverrides>({
    fallback_policy: null,
    beta_policy_mode: null,
    unknown_beta_action: null,
    thinking_prefilter_enabled: null,
    thinking_signature_retry_enabled: null,
    thinking_tool_downgrade_retry_enabled: null,
    fingerprint_unification: null,
    metadata_passthrough: null,
    url_redaction_enabled: null
  })
  const claudeCustomizationState = ref<ClaudeCustomizationState>('idle')
  const claudeCustomizationSchema = ref<ClaudeCustomizationField[]>([])
  const alignmentFields = computed(() => claudeCustomizationSchema.value.filter(field => field.group === 'official_alignment'))
  const alignmentHits = ref<Record<string, AlignmentHitCounts> | null>()
  const ignoredOverrides = ref<string[]>([])
  const alignmentGlobal = ref<Record<string, string>>({})

  watch([() => props.show, () => props.account?.platform === 'anthropic'], async ([show, anthropic], _, onCleanup) => {
    claudeCustomizationSchema.value = []
    if (!show || !anthropic) return
    let current = true
    onCleanup(() => { current = false })
    try {
      const schema = await adminAPI.settings.getClaudeCustomizationSchema()
      if (current) claudeCustomizationSchema.value = schema
    } catch {
      // Schema failure only hides this card. The other sparse overrides remain editable.
    }
  }, { immediate: true })

  let claudeCustomizationSequence = 0
  let claudeCustomizationAccountID: number | null = null
  let initialClaudeOverrides: ClaudeOverrides = {}

  const resetClaudeCustomization = () => {
    claudeCustomizationSequence++
    claudeCustomizationAccountID = null
    claudeCustomizationState.value = 'idle'
    ignoredOverrides.value = []
    alignmentGlobal.value = {}
    alignmentHits.value = null
    initialClaudeOverrides = {}
    for (const key of Object.keys(claudeOverrides)) claudeOverrides[key] = null
  }

  const loadClaudeCustomization = async (accountID: number) => {
    resetClaudeCustomization()
    if (props.account?.platform !== 'anthropic') return
    const sequence = claudeCustomizationSequence
    claudeCustomizationState.value = 'loading'
    try {
      const response = await adminAPI.accounts.getClaudeCustomization(accountID)
      if (sequence !== claudeCustomizationSequence || !props.show || props.account?.id !== accountID) return
      const overrides = response.overrides || {}
      for (const key of new Set([...Object.keys(claudeOverrides), ...Object.keys(overrides), ...alignmentFields.value.map(field => field.key)])) {
        claudeOverrides[key] = Object.prototype.hasOwnProperty.call(overrides, key)
          ? (overrides[key] as boolean | string | null)
          : null
      }
      alignmentGlobal.value = Object.fromEntries(
        Object.entries(response.global ?? {}).filter((entry): entry is [string, string] => typeof entry[1] === 'string')
      )
      ignoredOverrides.value = response.ignored_overrides ?? []
      alignmentHits.value = response.hits
      initialClaudeOverrides = { ...claudeOverrides }
      claudeCustomizationAccountID = accountID
      claudeCustomizationState.value = 'ready'
    } catch {
      // Account editing remains usable if the optional compatibility endpoint is unavailable.
      if (sequence === claudeCustomizationSequence) claudeCustomizationState.value = 'error'
    }
  }

  const pendingClaudeCustomization = (accountID: number) => {
    if (claudeCustomizationState.value !== 'ready' || claudeCustomizationAccountID !== accountID) return null
    const changes = Object.entries(claudeOverrides).filter(([key, value]) => {
      const field = claudeCustomizationSchema.value.find(field => field.key === key)
      if (value === (initialClaudeOverrides[key] ?? null)) return false
      if (value === null && ignoredOverrides.value.includes(key)) return true
      return field?.account_overridable !== false && field?.global_only !== true &&
        (!field?.account_types?.length || (props.account && field.account_types.includes(props.account.type)))
    })
    return changes.length ? Object.fromEntries(changes.map(([key, value]) => [key, value ?? null])) : null
  }

  return {
    claudeOverrides,
    claudeCustomizationState,
    alignmentFields,
    alignmentHits,
    ignoredOverrides,
    alignmentGlobal,
    resetClaudeCustomization,
    loadClaudeCustomization,
    pendingClaudeCustomization
  }
}
