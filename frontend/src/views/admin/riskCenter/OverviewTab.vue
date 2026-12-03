<template>
  <div class="space-y-4">
    <label class="flex w-fit items-center gap-3 text-sm font-medium">
      <span>{{ t('admin.riskCenter.overview.range') }}</span>
      <select v-model="range" class="input w-auto" data-test="range">
        <option value="24h">{{ t('admin.riskCenter.overview.last24Hours') }}</option>
        <option value="7d">{{ t('admin.riskCenter.overview.last7Days') }}</option>
      </select>
    </label>

    <RiskLoadState :loading="loading" :failed="failed" @retry="load">
      <template v-if="data">
        <dl class="grid grid-cols-2 gap-3 lg:grid-cols-4">
          <div v-for="metric in metrics" :key="metric.key" class="card p-4">
            <dt class="text-sm text-gray-500 dark:text-gray-400">{{ metric.label }}</dt>
            <dd :data-test="metric.key" class="mt-1 text-2xl font-semibold tabular-nums">{{ metric.value }}</dd>
          </div>
        </dl>

        <section class="card space-y-4 p-4 sm:p-5">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.overview.trend') }}</h2>
          <div v-if="chartData.datasets.length" class="h-64">
            <TrendLineChart
              :data="chartData"
              :options="chartOptions"
              :aria-label="t('admin.riskCenter.overview.trend')"
            />
          </div>
          <p v-else class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.overview.noTrend') }}</p>
          <dl v-if="data.by_category?.length" class="flex flex-wrap gap-x-5 gap-y-2 text-sm">
            <div v-for="item in data.by_category" :key="item.category" class="flex items-center gap-2">
              <dt class="text-gray-500 dark:text-gray-400">{{ label('categories', item.category) }}</dt>
              <dd class="font-medium tabular-nums">{{ item.count }}</dd>
            </div>
          </dl>
        </section>

        <section class="space-y-3">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.overview.topUsers') }}</h2>
          <DataTable :columns="columns" :data="data.top_users ?? []" row-key="user_id">
            <template #cell-user="{ row }">
              <RouterLink :to="profileLocation(row.user_id)" class="font-medium text-primary-700 underline dark:text-primary-400">
                {{ row.email || row.username || `#${row.user_id}` }}
              </RouterLink>
            </template>
            <template #cell-active_penalty="{ row }">
              {{ row.active_penalty ? `${label('actions', row.active_penalty.kind)} · ${scopeLabel(row.active_penalty)}` : '—' }}
            </template>
            <template #empty>{{ t('admin.riskCenter.overview.noTopUsers') }}</template>
          </DataTable>
        </section>
      </template>
    </RiskLoadState>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import type { ChartData, ChartOptions } from 'chart.js'
import DataTable from '@/components/common/DataTable.vue'
import TrendLineChart from '@/components/charts/TrendLineChart.vue'
import { getOverview } from '@/api/admin/riskCenter'
import type { OverviewRange } from '@/types/riskCenter'
import { formatDateTime } from '@/utils/format'
import RiskLoadState from './RiskLoadState.vue'
import { profileLocation, useRiskLabels } from './riskLabels'
import { useRiskQuery } from './useRiskQuery'

const { t } = useI18n()
const { label, scopeLabel } = useRiskLabels()
const range = ref<OverviewRange>('24h')
const { data, loading, failed, load } = useRiskQuery(signal => getOverview(range.value, signal))
watch(range, load, { immediate: true })

const metrics = computed(() => [
  { key: 'active-blocks', label: t('admin.riskCenter.overview.activeBlocks'), value: data.value?.active_blocks },
  { key: 'active-disables', label: t('admin.riskCenter.overview.activeDisables'), value: data.value?.active_disables },
  { key: 'refusals-total', label: t('admin.riskCenter.overview.refusals'), value: data.value?.refusals_total },
  { key: 'counted-total', label: t('admin.riskCenter.overview.counted'), value: data.value?.counted_total },
])

const columns = computed(() => [
  { key: 'user', label: t('admin.riskCenter.fields.user') },
  { key: 'refusals', label: t('admin.riskCenter.overview.refusals') },
  { key: 'current_strikes', label: t('admin.riskCenter.fields.strikes') },
  { key: 'active_penalty', label: t('admin.riskCenter.profile.activePenalties') },
])

const colors = ['#0891b2', '#7c3aed', '#ea580c', '#db2777', '#059669', '#64748b']
const chartData = computed<ChartData<'line'>>(() => {
  const buckets = data.value?.trend ?? []
  const categories = [...new Set(buckets.flatMap(bucket => Object.keys(bucket.by_category ?? {})))].sort()
  const timeOptions: Intl.DateTimeFormatOptions = { month: 'short', day: 'numeric' }
  if (range.value === '24h') Object.assign(timeOptions, { hour: '2-digit', minute: '2-digit' })
  return {
    labels: buckets.map(bucket => formatDateTime(bucket.bucket_start, timeOptions)),
    datasets: categories.map((category, index) => ({
      label: label('categories', category),
      data: buckets.map(bucket => bucket.by_category?.[category] ?? 0),
      borderColor: colors[index % colors.length],
      fill: false,
    })),
  }
})
const chartOptions: ChartOptions<'line'> = { scales: { y: { beginAtZero: true, ticks: { precision: 0 } } } }
</script>
