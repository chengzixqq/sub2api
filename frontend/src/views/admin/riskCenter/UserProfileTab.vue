<template>
  <div class="space-y-4">
    <form class="card flex flex-wrap items-end gap-3 p-4" @submit.prevent="selectUser">
      <label>
        <span class="input-label">{{ t('admin.riskCenter.fields.userId') }}</span>
        <input v-model.trim="draftId" name="user_id" inputmode="numeric" class="input" :aria-invalid="invalidId" />
      </label>
      <button type="submit" class="btn btn-primary">{{ t('common.search') }}</button>
      <p v-if="invalidId" class="w-full text-sm text-red-600 dark:text-red-400" role="alert">
        {{ t('admin.riskCenter.invalidId') }}
      </p>
    </form>

    <RiskLoadState :loading="loading" :failed="failed" @retry="load">
      <template v-if="data">
        <section class="card space-y-4 p-4 sm:p-5">
          <div class="flex flex-wrap items-start justify-between gap-3">
            <div class="min-w-0">
              <h2 class="break-words text-lg font-semibold">{{ userLabel }}</h2>
              <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">
                #{{ data.user.id }} · {{ label('statuses', data.user.status) }}
              </p>
            </div>
            <button type="button" class="btn btn-secondary btn-sm" data-test="reset-strikes" @click="openReset">
              {{ t('admin.riskCenter.penalties.reset') }}
            </button>
          </div>
          <dl class="grid gap-3 text-sm sm:grid-cols-3">
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ data.policy
                ? t('admin.riskCenter.profile.windowStrikesMinutes', { minutes: data.policy.count_window_minutes })
                : t('admin.riskCenter.profile.windowStrikes', { hours: data.window_hours }) }}</dt>
              <dd class="mt-1 font-semibold tabular-nums" data-test="profile-strikes">{{ data.current_strikes }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.profile.resetAt') }}</dt>
              <dd class="mt-1 font-medium">{{ data.strike_reset_at ? formatDateTime(data.strike_reset_at) : '—' }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.profile.nextAction') }}</dt>
              <dd class="mt-1 font-medium" data-test="profile-next-action">{{ nextAction }}</dd>
            </div>
          </dl>
        </section>

        <section v-if="data.policy" class="card space-y-4 p-4 sm:p-5" data-test="profile-policy">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.profile.policy') }}</h2>
          <dl class="grid gap-4 text-sm sm:grid-cols-2">
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.profile.policySource') }}</dt>
              <dd class="mt-1 break-words font-medium">{{ policySource }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.blockScope') }}</dt>
              <dd class="mt-1 font-medium">{{ label('scopes', data.policy.block_scope) }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.blockMode') }}</dt>
              <dd class="mt-1 font-medium">{{ t(`admin.riskCenter.settings.blockModes.${data.policy.block_mode}`) }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.durations') }}</dt>
              <dd class="mt-1 font-medium" data-test="policy-durations">
                {{ t('admin.riskCenter.profile.minutes', { minutes: data.policy.block_durations_minutes.join(', ') }) }}
                <span v-if="data.policy.block_mode === 'ladder'" class="block text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.durationsHint') }}</span>
              </dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.actions.disable') }}</dt>
              <dd class="mt-1 font-medium" data-test="policy-disable">{{ data.policy.disable_enabled ? t('common.yes') : t('common.no') }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.disableAfter') }}</dt>
              <dd class="mt-1 font-medium" data-test="policy-disable-threshold">{{ data.policy.disable_after_strikes }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.disableDuration') }}</dt>
              <dd class="mt-1 font-medium" data-test="policy-disable-duration">{{ t('admin.riskCenter.profile.minutes', { minutes: data.policy.disable_minutes }) }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.countWindow') }}</dt>
              <dd class="mt-1 font-medium" data-test="policy-window">{{ t('admin.riskCenter.profile.minutes', { minutes: data.policy.count_window_minutes }) }}</dd>
            </div>
          </dl>
        </section>

        <section class="space-y-3" data-test="profile-active">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.profile.activePenalties') }}</h2>
          <RiskPenaltyTable :rows="data.active_penalties ?? []" active />
        </section>
        <section class="space-y-3" data-test="profile-events">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.profile.recentEvents') }}</h2>
          <RiskEventTable :rows="data.recent_events ?? []" />
        </section>
        <section class="space-y-3" data-test="profile-history">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.tabs.history') }}</h2>
          <RiskPenaltyTable :rows="data.penalty_history ?? []" />
        </section>

        <section class="card space-y-4 p-4 sm:p-5">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.profile.moderation') }}</h2>
            <RouterLink to="/admin/risk-control" class="btn btn-secondary btn-sm" data-test="content-moderation-link">
              {{ t('admin.riskCenter.openModeration') }}
            </RouterLink>
          </div>
          <dl class="grid grid-cols-2 gap-3 text-sm">
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.profile.flaggedCount') }}</dt>
              <dd class="mt-1 font-semibold tabular-nums" data-test="moderation-flagged">{{ data.content_moderation.flagged_count_window }}</dd>
            </div>
            <div>
              <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.profile.autoBanned') }}</dt>
              <dd class="mt-1 font-medium">{{ data.content_moderation.auto_banned ? t('common.yes') : t('common.no') }}</dd>
            </div>
          </dl>
          <ul v-if="data.content_moderation.recent_flagged?.length" class="divide-y divide-gray-100 text-sm dark:divide-dark-700">
            <li v-for="hit in data.content_moderation.recent_flagged" :key="hit.id" class="flex flex-wrap gap-x-3 gap-y-1 py-2">
              <time :datetime="hit.created_at" class="text-gray-500 dark:text-gray-400">{{ formatDateTime(hit.created_at) }}</time>
              <span>{{ hit.category || '—' }}</span>
              <span>{{ label('moderationActions', hit.action) }}</span>
            </li>
          </ul>
          <p v-else class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.profile.noFlagged') }}</p>
        </section>
      </template>
      <p v-else class="card p-4 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.profile.selectUser') }}</p>
    </RiskLoadState>
    <RiskNoteDialog :key="userId ?? undefined" :action="resetAction" @close="resetAction = null" @completed="onResetCompleted" />
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { getProfile } from '@/api/admin/riskCenter'
import { formatDateTime } from '@/utils/format'
import RiskEventTable from './RiskEventTable.vue'
import RiskLoadState from './RiskLoadState.vue'
import RiskNoteDialog, { type RiskNoteAction } from './RiskNoteDialog.vue'
import RiskPenaltyTable from './RiskPenaltyTable.vue'
import { parseRiskId, useRiskLabels } from './riskLabels'
import { useRiskQuery } from './useRiskQuery'

const props = defineProps<{ userId: number | null }>()
const emit = defineEmits<{ selectUser: [id: number] }>()
const { t } = useI18n()
const { label } = useRiskLabels()
const draftId = ref('')
const invalidId = ref(false)
const resetAction = ref<RiskNoteAction | null>(null)
const { data, loading, failed, clear, load } = useRiskQuery(async signal =>
  props.userId === null ? null : getProfile(props.userId, signal),
)

watch(() => props.userId, id => {
  draftId.value = id === null ? '' : String(id)
  invalidId.value = false
  resetAction.value = null
  if (id === null) clear()
  else void load()
}, { immediate: true })

function selectUser() {
  const id = parseRiskId(draftId.value)
  invalidId.value = id === null
  if (id === null) return
  if (id === props.userId) void load()
  else emit('selectUser', id)
}

const userLabel = computed(() => {
  const user = data.value?.user
  return user ? user.email || user.username || `#${user.id}` : ''
})

const policySource = computed(() => {
  const policy = data.value?.policy
  if (!policy) return ''
  if (policy.source === 'user' && policy.name) return policy.name
  return t(`admin.riskCenter.profile.policySources.${policy.source}`)
})

function openReset() {
  const user = data.value?.user
  if (!user) return
  resetAction.value = { kind: 'reset', id: user.id, user: userLabel.value }
}

function onResetCompleted() {
  resetAction.value = null
  void load()
}

const nextAction = computed(() => {
  const action = data.value?.next_action
  if (!action) return '—'
  return action.kind === 'disable'
    ? t('admin.riskCenter.profile.nextDisable', { minutes: data.value?.policy?.disable_minutes ?? action.duration_minutes ?? (action.hours ?? 0) * 60 })
    : t('admin.riskCenter.profile.nextBlock', { minutes: action.duration_minutes })
})
</script>
