<template>
  <div class="space-y-3">
    <div class="flex justify-end">
      <button type="button" class="btn btn-secondary btn-sm" :disabled="loading" @click="refresh">
        {{ t('common.refresh') }}
      </button>
    </div>
    <RiskLoadState :loading="loading" :failed="failed" @retry="refresh">
      <RiskPenaltyTable :rows="data?.items ?? []" active show-user>
        <template #actions="{ row }">
          <div class="flex flex-wrap gap-2">
            <button type="button" class="btn btn-secondary btn-sm" data-test="lift" @click="openAction('lift', row)">
              {{ t('admin.riskCenter.penalties.lift') }}
            </button>
            <button type="button" class="btn btn-secondary btn-sm" data-test="reset-strikes" @click="openAction('reset', row)">
              {{ t('admin.riskCenter.penalties.reset') }}
            </button>
          </div>
        </template>
      </RiskPenaltyTable>
      <Pagination
        v-if="data?.total"
        :total="data.total"
        :page="page"
        :page-size="pageSize"
        @update:page="changePage"
        @update:page-size="changePageSize"
      />
    </RiskLoadState>
    <RiskNoteDialog :action="action" @close="action = null" @completed="onCompleted" />
  </div>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Pagination from '@/components/common/Pagination.vue'
import { listPenalties } from '@/api/admin/riskCenter'
import type { Penalty, PenaltyFilters } from '@/types/riskCenter'
import RiskLoadState from './RiskLoadState.vue'
import RiskNoteDialog, { type RiskNoteAction } from './RiskNoteDialog.vue'
import RiskPenaltyTable from './RiskPenaltyTable.vue'
import { useRiskPage } from './useRiskQuery'

const { t } = useI18n()
const { data, loading, failed, page, pageSize, refresh, changePage, changePageSize } =
  useRiskPage<Penalty, PenaltyFilters>(listPenalties, { state: 'active' })
const action = ref<RiskNoteAction | null>(null)

function openAction(kind: 'lift' | 'reset', row: Penalty) {
  const user = row.user_email || row.username || `#${row.user_id}`
  action.value = kind === 'lift'
    ? { kind, id: row.id, user, penaltyKind: row.kind }
    : { kind, id: row.user_id, user }
}

function onCompleted() {
  action.value = null
  void refresh()
}

onMounted(refresh)
</script>
