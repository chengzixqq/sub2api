import { ref, type Ref } from 'vue'
import { adminAPI } from '@/api/admin'
import type { Account, CreateAccountRequest } from '@/types'

export function useAccountDispatchScope(isOwner: Readonly<Ref<boolean>>) {
  const authorizedOnly = ref(false)

  const accountDispatchOptions = (groupIDs: number[] | undefined) => {
    if (!isOwner.value || !authorizedOnly.value) return {}
    return {
      dispatch_scope: 'authorized_only',
      skip_default_group_bind: (groupIDs?.length ?? 0) === 0
    } as const
  }

  const createAccountWithDispatchScope = (payload: CreateAccountRequest) => {
    return adminAPI.accounts.create({ ...payload, ...accountDispatchOptions(payload.group_ids) })
  }

  function changedDispatchScope(currentScope: Account['dispatch_scope']) {
    if (!isOwner.value || authorizedOnly.value === (currentScope === 'authorized_only')) return null
    return authorizedOnly.value ? 'authorized_only' : 'shared'
  }

  return { authorizedOnly, accountDispatchOptions, createAccountWithDispatchScope, changedDispatchScope }
}
