import { computed, type Ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import type { Account } from '@/types'
import {
  applyHeaderOverride,
  headerOverrideHasVariable,
  splitHeaderOverridesObject,
  validateHeaderOverrideRows,
  HEADER_OVERRIDES_CREDENTIAL_KEY,
  type HeaderOverrideRow
} from '@/components/account/credentialsBuilder'

interface EditAccountHeaderOverrideOptions {
  isOwner: Readonly<Ref<boolean>>
  headerOverrideEnabled: Readonly<Ref<boolean>>
  headerOverrideRows: Readonly<Ref<HeaderOverrideRow[]>>
  headerOverrideAllowVariables: Readonly<Ref<boolean>>
  headerOverrideCapable: Readonly<Ref<boolean>>
}

export function useEditAccountHeaderOverride(account: () => Account | null, options: EditAccountHeaderOverrideOptions) {
  const {
    isOwner,
    headerOverrideEnabled,
    headerOverrideRows,
    headerOverrideAllowVariables,
    headerOverrideCapable
  } = options
  const { t } = useI18n()
  const appStore = useAppStore()

  const savedHeaderOverrideRows = computed(() =>
    splitHeaderOverridesObject(account()?.credentials?.[HEADER_OVERRIDES_CREDENTIAL_KEY])
  )
  const lockedHeaderOverrideRows = computed(() =>
    isOwner.value ? [] : savedHeaderOverrideRows.value.filter((row) => headerOverrideHasVariable(row.value))
  )
  const identityHeaderSettingsLocked = computed(() => lockedHeaderOverrideRows.value.length > 0)
  const savedEditableHeaderOverrideRows = computed(() => identityHeaderSettingsLocked.value
    ? savedHeaderOverrideRows.value.filter((row) => !headerOverrideHasVariable(row.value))
    : savedHeaderOverrideRows.value)

  const applyEditableHeaderOverride = (credentials: Record<string, unknown>): boolean => {
    if (!headerOverrideCapable.value) return true
    if (identityHeaderSettingsLocked.value) {
      const savedRows = savedEditableHeaderOverrideRows.value
      const rows = headerOverrideRows.value.filter(({ name, value }) => name.trim() || value.trim())
      if (rows.length === savedRows.length && rows.every((row, index) =>
        row.name === savedRows[index].name && row.value === savedRows[index].value
      )) return true

      // 保留模板名称参与重名和条目数校验。
      const reservedRows = lockedHeaderOverrideRows.value.map(({ name }) => ({ name, value: '' }))
      const error = validateHeaderOverrideRows([...reservedRows, ...rows], { allowVariables: false })
      if (error) {
        appStore.showError(t(`admin.accounts.headerOverride.${error}`))
        return false
      }

      // PATCH 会替换整个映射。模板沿用原始键和值，启停状态留在已有凭据中。
      credentials[HEADER_OVERRIDES_CREDENTIAL_KEY] = Object.fromEntries([
        ...lockedHeaderOverrideRows.value.map(({ name, value }) => [name, value]),
        ...rows.map(({ name, value }) => [name.trim().toLowerCase(), value.trim()])
      ])
      return true
    }
    if (headerOverrideEnabled.value) {
      const error = validateHeaderOverrideRows(headerOverrideRows.value, {
        allowVariables: headerOverrideAllowVariables.value
      })
      if (error) {
        appStore.showError(t(`admin.accounts.headerOverride.${error}`))
        return false
      }
    }
    applyHeaderOverride(credentials, headerOverrideEnabled.value, headerOverrideRows.value, 'edit')
    return true
  }

  return {
    lockedHeaderOverrideRows,
    identityHeaderSettingsLocked,
    savedEditableHeaderOverrideRows,
    applyEditableHeaderOverride
  }
}
