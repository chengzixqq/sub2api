import { useI18n } from 'vue-i18n'
import type { PenaltyBrief } from '@/types/riskCenter'

export function parseRiskId(value: unknown): number | null {
  if (typeof value !== 'string' || !/^\d+$/.test(value.trim())) return null
  const id = Number(value)
  return Number.isSafeInteger(id) && id > 0 ? id : null
}

export function profileLocation(userId: number) {
  return { name: 'AdminRiskCenter', query: { tab: 'profile', user_id: String(userId) } }
}

export function useRiskLabels() {
  const { t, te } = useI18n()
  function label(group: string, value: string | null) {
    if (!value) return '—'
    const key = `admin.riskCenter.${group}.${value}`
    return te(key) ? t(key) : value
  }

  function scopeLabel(penalty: PenaltyBrief) {
    const scope = label('scopes', penalty.scope_type)
    const target = penalty.scope_name || (penalty.scope_id === null ? '' : `#${penalty.scope_id}`)
    return target ? `${scope} · ${target}` : scope
  }

  return { label, scopeLabel }
}
