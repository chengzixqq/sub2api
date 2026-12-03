<template>
  <div class="space-y-3">
    <form class="card flex flex-wrap items-end gap-3 p-4" @submit.prevent="apply" @reset.prevent="reset">
      <label>
        <span class="input-label">{{ t('admin.riskCenter.fields.userId') }}</span>
        <input v-model.trim="userId" name="user_id" inputmode="numeric" class="input" />
      </label>
      <label>
        <span class="input-label">{{ t('admin.riskCenter.fields.action') }}</span>
        <select v-model="kind" name="kind" class="input">
          <option value="">{{ t('common.all') }}</option>
          <option value="block">{{ t('admin.riskCenter.actions.block') }}</option>
          <option value="disable">{{ t('admin.riskCenter.actions.disable') }}</option>
        </select>
      </label>
      <button type="submit" class="btn btn-primary">{{ t('common.apply') }}</button>
      <button type="reset" class="btn btn-secondary">{{ t('common.reset') }}</button>
      <p v-if="invalidId" class="w-full text-sm text-red-600 dark:text-red-400" role="alert">
        {{ t('admin.riskCenter.invalidId') }}
      </p>
    </form>

    <RiskLoadState :loading="loading" :failed="failed" @retry="refresh">
      <RiskPenaltyTable :rows="data?.items ?? []" show-user />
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
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Pagination from '@/components/common/Pagination.vue'
import { listPenalties } from '@/api/admin/riskCenter'
import type { Penalty, PenaltyFilters, PenaltyKind } from '@/types/riskCenter'
import RiskLoadState from './RiskLoadState.vue'
import RiskPenaltyTable from './RiskPenaltyTable.vue'
import { parseRiskId } from './riskLabels'
import { useRiskPage } from './useRiskQuery'

const { t } = useI18n()
const { data, loading, failed, page, pageSize, refresh, applyFilters, changePage, changePageSize } =
  useRiskPage<Penalty, PenaltyFilters>(listPenalties, { state: 'all' })
const userId = ref('')
const kind = ref<PenaltyKind | ''>('')
const invalidId = ref(false)

function apply() {
  const id = parseRiskId(userId.value)
  invalidId.value = Boolean(userId.value) && id === null
  if (invalidId.value) return
  const filters: PenaltyFilters = { state: 'all' }
  if (id !== null) filters.user_id = id
  if (kind.value) filters.kind = kind.value
  void applyFilters(filters)
}

function reset() {
  userId.value = ''
  kind.value = ''
  apply()
}

onMounted(refresh)
</script>
