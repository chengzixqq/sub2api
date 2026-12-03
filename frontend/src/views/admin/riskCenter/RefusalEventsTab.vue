<template>
  <div class="space-y-3">
    <form class="card space-y-3 p-4" @submit.prevent="apply" @reset.prevent="reset">
      <div class="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
        <label v-for="filter in idFilters" :key="filter.key">
          <span class="input-label">{{ filter.label }}</span>
          <input v-model.trim="draft[filter.key]" :name="filter.key" inputmode="numeric" class="input" />
        </label>
        <label>
          <span class="input-label">{{ t('admin.riskCenter.fields.category') }}</span>
          <select v-model="draft.category" name="category" class="input">
            <option value="">{{ t('common.all') }}</option>
            <option v-for="category in refusalCategories" :key="category" :value="category">{{ label('categories', category) }}</option>
          </select>
        </label>
        <label>
          <span class="input-label">{{ t('admin.riskCenter.events.from') }}</span>
          <input v-model="draft.from" name="from" type="datetime-local" class="input" />
        </label>
        <label>
          <span class="input-label">{{ t('admin.riskCenter.events.to') }}</span>
          <input v-model="draft.to" name="to" type="datetime-local" class="input" />
        </label>
      </div>
      <p v-if="filterError" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ t(filterError) }}</p>
      <div class="flex flex-wrap gap-2">
        <button type="submit" class="btn btn-primary">{{ t('common.apply') }}</button>
        <button type="reset" class="btn btn-secondary">{{ t('common.reset') }}</button>
      </div>
    </form>

    <RiskLoadState :loading="loading" :failed="failed" @retry="refresh">
      <RiskEventTable :rows="data?.items ?? []" show-user />
      <Pagination
        v-if="data?.total"
        :total="data.total"
        :page="page"
        :page-size="pageSize"
        @update:page="changePage"
        @update:page-size="changePageSize"
      />
    </RiskLoadState>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Pagination from '@/components/common/Pagination.vue'
import { listEvents } from '@/api/admin/riskCenter'
import { refusalCategories, type RefusalEvent, type RefusalEventFilters } from '@/types/riskCenter'
import RiskEventTable from './RiskEventTable.vue'
import RiskLoadState from './RiskLoadState.vue'
import { parseRiskId, useRiskLabels } from './riskLabels'
import { useRiskPage } from './useRiskQuery'

const { t } = useI18n()
const { label } = useRiskLabels()
const { data, loading, failed, page, pageSize, refresh, applyFilters, changePage, changePageSize } =
  useRiskPage<RefusalEvent, RefusalEventFilters>(listEvents, {})
const emptyDraft = { user_id: '', group_id: '', channel_id: '', category: '', from: '', to: '' }
const draft = reactive({ ...emptyDraft })
const filterError = ref('')
const idFilters = computed(() => [
  { key: 'user_id', label: t('admin.riskCenter.fields.userId') },
  { key: 'group_id', label: t('admin.riskCenter.fields.groupId') },
  { key: 'channel_id', label: t('admin.riskCenter.fields.channelId') },
] as const)

function apply() {
  filterError.value = ''
  const filters: RefusalEventFilters = {}
  for (const { key } of idFilters.value) {
    if (!draft[key]) continue
    const id = parseRiskId(draft[key])
    if (id === null) {
      filterError.value = 'admin.riskCenter.invalidId'
      return
    }
    filters[key] = id
  }
  if (draft.category) filters.category = draft.category
  const from = draft.from ? new Date(draft.from) : null
  const to = draft.to ? new Date(draft.to) : null
  if ((from && !Number.isFinite(from.getTime())) || (to && !Number.isFinite(to.getTime())) || (from && to && from > to)) {
    filterError.value = 'admin.riskCenter.events.invalidRange'
    return
  }
  if (from) filters.from = from.toISOString()
  if (to) filters.to = to.toISOString()
  void applyFilters(filters)
}

function reset() {
  Object.assign(draft, emptyDraft)
  apply()
}

onMounted(refresh)
</script>
