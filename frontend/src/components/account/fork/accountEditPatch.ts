import type { Account } from '@/types'
import { buildAccountMapPatch } from '@/components/account/accountMapPatch'
import { OPENCODE_GO_PROTOCOL_RULES_KEY } from '@/components/account/credentialsBuilder'

// 与后端 ValidateIdentityHeaderChange 的目标凭据字段保持一致。
const identityHeaderDestinationKeys = [
  'base_url', 'api_base_urls', 'api_protocol', 'account_mode', OPENCODE_GO_PROTOCOL_RULES_KEY, 'api_key'
]

export function buildAccountEditPatch(
  account: Account | null,
  updatePayload: Record<string, unknown>,
  identityHeaderSettingsLocked: boolean,
  dispatchScope: NonNullable<Account['dispatch_scope']> | null
): Record<string, unknown> {
  const patchPayload = { ...updatePayload }
  const credentialsPatch = buildAccountMapPatch(
    (account?.credentials as Record<string, unknown> | undefined) ?? {},
    patchPayload.credentials as Record<string, unknown> | undefined
  )
  if (identityHeaderSettingsLocked) {
    // 默认值回填也可能生成 PATCH。保留上报目标的原始凭据和代理。
    for (const key of identityHeaderDestinationKeys) delete credentialsPatch[key]
    delete patchPayload.proxy_id
  }
  const extraPatch = buildAccountMapPatch(
    (account?.extra as Record<string, unknown> | undefined) ?? {},
    patchPayload.extra as Record<string, unknown> | undefined
  )
  delete patchPayload.credentials
  delete patchPayload.extra
  if (Object.keys(credentialsPatch).length > 0) patchPayload.credentials_patch = credentialsPatch
  if (Object.keys(extraPatch).length > 0) patchPayload.extra_patch = extraPatch
  if (dispatchScope) patchPayload.dispatch_scope = dispatchScope
  return patchPayload
}
