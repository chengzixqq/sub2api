import { onScopeDispose, ref, shallowRef } from 'vue'
import { getPersistedPageSize } from '@/composables/usePersistedPageSize'
import type { PaginatedResponse } from '@/types'
import type { RiskPageParams } from '@/types/riskCenter'

export function useRiskQuery<T>(request: (signal: AbortSignal) => Promise<T>) {
  const data = shallowRef<T | null>(null)
  const loading = ref(false)
  const failed = ref(false)
  let controller: AbortController | undefined

  function clear() {
    controller?.abort()
    data.value = null
    failed.value = false
    loading.value = false
  }

  async function load() {
    clear()
    const current = new AbortController()
    controller = current
    loading.value = true
    try {
      const result = await request(current.signal)
      if (!current.signal.aborted) data.value = result
    } catch {
      if (!current.signal.aborted) failed.value = true
    } finally {
      if (!current.signal.aborted) loading.value = false
    }
  }

  onScopeDispose(() => controller?.abort())
  return { data, loading, failed, clear, load }
}

export function useRiskPage<T, Filters>(
  request: (params: Filters & RiskPageParams, signal: AbortSignal) => Promise<PaginatedResponse<T>>,
  initialFilters: Filters,
) {
  const page = ref(1)
  const pageSize = ref(getPersistedPageSize())
  let filters = initialFilters
  const query = useRiskQuery(signal => request({ ...filters, page: page.value, page_size: pageSize.value }, signal))

  async function refresh() {
    await query.load()
    const lastPage = query.data.value?.pages
    if (lastPage !== undefined && page.value > Math.max(1, lastPage)) {
      page.value = Math.max(1, lastPage)
      await query.load()
    }
  }

  function applyFilters(next: Filters) {
    filters = next
    page.value = 1
    return refresh()
  }

  function changePage(next: number) {
    page.value = next
    return refresh()
  }

  function changePageSize(next: number) {
    pageSize.value = next
    return changePage(1)
  }

  return { ...query, page, pageSize, refresh, applyFilters, changePage, changePageSize }
}
