<template>
  <DataTable :columns="columns" :data="rows">
    <template #cell-user="{ row }">
      <RouterLink :to="profileLocation(row.user_id)" class="font-medium text-primary-700 underline dark:text-primary-400">
        {{ row.user_email || row.username || `#${row.user_id}` }}
      </RouterLink>
    </template>
    <template #cell-kind="{ row }">
      <span class="badge" :class="row.kind === 'disable' ? 'badge-danger' : 'badge-warning'">
        {{ label('actions', row.kind) }}
      </span>
    </template>
    <template #cell-scope="{ row }">{{ scopeLabel(row) }}</template>
    <template #cell-trigger_category="{ row }">
      {{ row.trigger_category === null && row.trigger_event_id !== null ? label('categories', 'unknown') : label('categories', row.trigger_category) }}
    </template>
    <template #cell-status="{ row }">{{ label('statuses', row.status) }}</template>
    <template #cell-starts_at="{ row }">{{ formatDateTime(row.starts_at) }}</template>
    <template #cell-ends_at="{ row }">{{ formatDateTime(row.ends_at) }}</template>
    <template #cell-remaining="{ row }">
      <time class="tabular-nums" :datetime="row.ends_at" :title="formatDateTime(row.ends_at)">
        {{ remaining(row.ends_at) }}
      </time>
    </template>
    <template #cell-lift_note="{ row }">
      <div class="max-w-64 whitespace-normal break-words">{{ row.lift_note || '—' }}</div>
      <div v-if="row.lifted_at" class="mt-1 text-xs text-gray-500 dark:text-gray-400">
        {{ formatDateTime(row.lifted_at) }}
        <span v-if="row.lifted_by_email || row.lifted_by"> · {{ row.lifted_by_email || `#${row.lifted_by}` }}</span>
      </div>
    </template>
    <template #cell-actions="{ row }"><slot name="actions" :row="row" /></template>
    <template #empty>{{ t(active ? 'admin.riskCenter.penalties.noActive' : 'admin.riskCenter.penalties.noHistory') }}</template>
  </DataTable>
</template>

<script setup lang="ts">
import { computed, ref, useSlots } from 'vue'
import { useIntervalFn } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import DataTable from '@/components/common/DataTable.vue'
import type { Penalty } from '@/types/riskCenter'
import { formatDateTime } from '@/utils/format'
import { profileLocation, useRiskLabels } from './riskLabels'

const props = defineProps<{ rows: Penalty[]; active?: boolean; showUser?: boolean }>()
const slots = useSlots()
const { t } = useI18n()
const { label, scopeLabel } = useRiskLabels()

const now = ref(Date.now())
useIntervalFn(() => { now.value = Date.now() }, 1000, { immediate: props.active })

function remaining(endsAt: string) {
  const seconds = Math.max(0, Math.ceil((Date.parse(endsAt) - now.value) / 1000))
  if (!Number.isFinite(seconds)) return '—'
  return t('admin.riskCenter.penalties.remainingTime', {
    hours: Math.floor(seconds / 3600),
    minutes: Math.floor(seconds / 60) % 60,
    seconds: seconds % 60,
  })
}

const columns = computed(() => [
  ...(props.showUser ? [{ key: 'user', label: t('admin.riskCenter.fields.user') }] : []),
  { key: 'kind', label: t('admin.riskCenter.fields.action') },
  { key: 'scope', label: t('admin.riskCenter.fields.scope') },
  { key: 'strike_no', label: t('admin.riskCenter.fields.strikeNumber') },
  { key: 'trigger_category', label: t('admin.riskCenter.fields.triggerCategory') },
  ...(props.active
    ? [{ key: 'remaining', label: t('admin.riskCenter.penalties.remaining') }]
    : [
        { key: 'status', label: t('common.status') },
        { key: 'starts_at', label: t('admin.riskCenter.penalties.startsAt') },
        { key: 'ends_at', label: t('admin.riskCenter.penalties.endsAt') },
        { key: 'lift_note', label: t('admin.riskCenter.penalties.liftNote') },
      ]),
  ...(slots.actions ? [{ key: 'actions', label: t('common.actions') }] : []),
])
</script>
