import type { RefusalPenaltyConfigResponse, RefusalPenaltyRule } from '@/types/riskCenter'

export const durationUnits = { minutes: 1, hours: 60, days: 1440 } as const
type DurationUnit = keyof typeof durationUnits
type NumberInput = number | string

interface DurationDraft {
  value: NumberInput
  unit: DurationUnit
}

export interface PolicyDraft {
  block_scope: RefusalPenaltyRule['block_scope']
  block_mode: RefusalPenaltyRule['block_mode']
  block_durations_minutes: NumberInput[]
  disable_enabled: boolean
  disable_after_strikes: NumberInput
  disable_duration: DurationDraft
  count_window: DurationDraft
}

function durationDraft(minutes: number): DurationDraft {
  if (minutes > 0 && minutes % 1440 === 0) return { value: minutes / 1440, unit: 'days' }
  if (minutes > 0 && minutes % 60 === 0) return { value: minutes / 60, unit: 'hours' }
  return { value: minutes, unit: 'minutes' }
}

export function createPolicyDraft(rule: RefusalPenaltyRule | RefusalPenaltyConfigResponse): PolicyDraft {
  const legacy = rule as RefusalPenaltyConfigResponse
  return {
    block_scope: rule.block_scope,
    block_mode: rule.block_mode ?? 'ladder',
    block_durations_minutes: [...rule.block_durations_minutes],
    disable_enabled: rule.disable_enabled ?? true,
    disable_after_strikes: rule.disable_after_strikes,
    disable_duration: durationDraft(rule.disable_minutes ?? (legacy.disable_hours ?? 24) * 60),
    count_window: durationDraft(rule.count_window_minutes ?? (legacy.count_window_hours ?? 24) * 60),
  }
}

export function policyPayload(draft: PolicyDraft): RefusalPenaltyRule {
  return {
    block_scope: draft.block_scope,
    block_mode: draft.block_mode,
    block_durations_minutes: draft.block_durations_minutes.map(Number),
    disable_enabled: draft.disable_enabled,
    disable_after_strikes: Number(draft.disable_after_strikes),
    disable_minutes: Number(draft.disable_duration.value) * durationUnits[draft.disable_duration.unit],
    count_window_minutes: Number(draft.count_window.value) * durationUnits[draft.count_window.unit],
  }
}

function inRange(value: NumberInput, max: number) {
  return typeof value === 'number' && Number.isInteger(value) && value >= 1 && value <= max
}

function validDuration(duration: DurationDraft) {
  return inRange(duration.value, 525600) && inRange(Number(duration.value) * durationUnits[duration.unit], 525600)
}

export function invalidPolicyFields(draft: PolicyDraft) {
  const durations = draft.block_durations_minutes
  return {
    block_durations_minutes: durations.length < 1 || durations.length > (draft.block_mode === 'fixed' ? 1 : 20)
      || durations.some(value => !inRange(value, 10080)),
    disable_after_strikes: !inRange(draft.disable_after_strikes, 100),
    disable_minutes: !validDuration(draft.disable_duration),
    count_window_minutes: !validDuration(draft.count_window),
  }
}
