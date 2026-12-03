<template>
  <DataTable :columns="columns" :data="rows">
    <template #cell-created_at="{ row }">{{ formatDateTime(row.created_at) }}</template>
    <template #cell-user="{ row }">
      <RouterLink :to="profileLocation(row.user_id)" class="font-medium text-primary-700 underline dark:text-primary-400">
        {{ row.user_email || row.username || `#${row.user_id}` }}
      </RouterLink>
    </template>
    <template #cell-category="{ row }">{{ label('categories', row.category) }}</template>
    <template #cell-group="{ row }">{{ row.group_name || (row.group_id == null ? '—' : `#${row.group_id}`) }}</template>
    <template #cell-channel="{ row }">{{ row.channel_name || (row.channel_id == null ? '—' : `#${row.channel_id}`) }}</template>
    <template #cell-counted="{ row }">{{ row.counted ? t('common.yes') : t('common.no') }}</template>
    <template #cell-action="{ row }">{{ label('actions', row.action) }}</template>
    <template #cell-actions="{ row }">
      <button type="button" class="btn btn-secondary btn-sm" data-test="event-details" @click="selected = row">
        {{ t('admin.riskCenter.events.details') }}
      </button>
    </template>
    <template #empty>{{ t('admin.riskCenter.events.empty') }}</template>
  </DataTable>
  <RiskEventDrawer :event="selected" @close="selected = null" />
</template>

<script setup lang="ts">
import { computed, shallowRef } from 'vue'
import { useI18n } from 'vue-i18n'
import DataTable from '@/components/common/DataTable.vue'
import type { RefusalEvent } from '@/types/riskCenter'
import { formatDateTime } from '@/utils/format'
import RiskEventDrawer from './RiskEventDrawer.vue'
import { profileLocation, useRiskLabels } from './riskLabels'

const props = defineProps<{ rows: RefusalEvent[]; showUser?: boolean }>()
const { t } = useI18n()
const { label } = useRiskLabels()
const selected = shallowRef<RefusalEvent | null>(null)
const columns = computed(() => [
  { key: 'created_at', label: t('admin.riskCenter.fields.createdAt') },
  ...(props.showUser ? [{ key: 'user', label: t('admin.riskCenter.fields.user') }] : []),
  { key: 'category', label: t('admin.riskCenter.fields.category') },
  { key: 'model', label: t('admin.riskCenter.fields.model') },
  ...(props.showUser ? [
    { key: 'group', label: t('admin.riskCenter.scopes.group') },
    { key: 'channel', label: t('admin.riskCenter.scopes.channel') },
  ] : []),
  { key: 'counted', label: t('admin.riskCenter.fields.counted') },
  { key: 'action', label: t('admin.riskCenter.fields.action') },
  { key: 'actions', label: t('common.actions') },
])
</script>
