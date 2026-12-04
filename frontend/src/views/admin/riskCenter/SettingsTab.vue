<template>
  <RiskLoadState :loading="loading" :failed="failed" @retry="load">
    <form v-if="draft" class="max-w-4xl space-y-5" novalidate @submit.prevent="save">
      <fieldset :disabled="saving" class="space-y-5">
        <section class="card space-y-5 p-4 sm:p-6">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.settings.global') }}</h2>
          <label class="flex items-center gap-2 text-sm font-medium">
            <input v-model="draft.enabled" name="enabled" type="checkbox" class="rounded border-gray-300 text-primary-600" />
            {{ t('admin.riskCenter.settings.enabled') }}
          </label>
          <fieldset class="space-y-3">
            <legend class="input-label">{{ t('admin.riskCenter.settings.groupMode') }}</legend>
            <label v-for="mode in groupModes" :key="mode" class="flex items-center gap-2 text-sm">
              <input v-model="draft.group_mode" type="radio" name="group_mode" :value="mode" />
              {{ t(`admin.riskCenter.settings.groupModes.${mode}`) }}
            </label>
            <EntityMultiPicker v-if="draft.group_mode !== 'all'" v-model="draft.group_ids" kind="group" data-test="group-picker" />
          </fieldset>
          <fieldset>
            <legend class="input-label">{{ t('admin.riskCenter.settings.countedCategories') }}</legend>
            <div class="grid gap-3 sm:grid-cols-2">
              <label v-for="category in refusalCategories" :key="category" class="flex items-center gap-2 text-sm">
                <input v-model="draft.categories[category]" :name="`category_${category}`" type="checkbox" class="rounded border-gray-300 text-primary-600" />
                {{ label('categories', category) }}
              </label>
            </div>
          </fieldset>
          <div class="space-y-2">
            <span class="input-label">{{ t('admin.riskCenter.settings.exemptIds') }}</span>
            <div data-test="exempt-users" class="rounded border p-2" :class="exemptConflict ? 'border-red-500' : 'border-transparent'" :aria-invalid="exemptConflict">
              <EntityMultiPicker v-model="draft.exempt_user_ids" kind="user" />
            </div>
          </div>
        </section>

        <section class="card space-y-4 p-4 sm:p-6" data-test="default-policy">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.settings.defaultPolicy') }}</h2>
          <p class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.disableAccountHint') }}</p>
          <RiskPolicyFields v-model="draft.rule" prefix="default" :submitted="submitted" />
        </section>

        <section class="space-y-4">
          <h2 class="text-lg font-semibold">{{ t('admin.riskCenter.settings.userPolicies') }}</h2>
          <div v-for="(policy, index) in draft.user_policies" :key="policy.id" class="card space-y-4 p-4 sm:p-6" data-test="user-policy">
            <div class="flex items-end gap-3">
              <label class="min-w-0 flex-1">
                <span class="input-label">{{ t('admin.riskCenter.settings.policyName') }}</span>
                <input v-model="policy.name" name="policy_name" class="input" :aria-invalid="submitted && Array.from(policy.name).length > 64" />
              </label>
              <button type="button" class="btn btn-secondary" data-test="remove-policy" @click="draft.user_policies.splice(index, 1)">{{ t('common.remove') }}</button>
            </div>
            <div class="space-y-2">
              <span class="input-label">{{ t('admin.riskCenter.fields.user') }}</span>
              <div
                data-test="policy-users"
                class="rounded border p-2"
                :class="hasUserConflict(policy) || (submitted && !validUserIds(policy.user_ids)) ? 'border-red-500' : 'border-transparent'"
                :aria-invalid="hasUserConflict(policy) || (submitted && !validUserIds(policy.user_ids))"
              >
                <EntityMultiPicker v-model="policy.user_ids" kind="user" />
              </div>
            </div>
            <RiskPolicyFields v-model="policy.rule" :prefix="`user-${policy.id}`" :submitted="submitted" />
          </div>
          <button type="button" class="btn btn-secondary" data-test="add-policy" :disabled="draft.user_policies.length >= 50" @click="addPolicy">
            {{ t('admin.riskCenter.settings.addPolicy') }}
          </button>
        </section>

        <p v-if="conflictUserIds.length" role="alert" data-test="user-conflict" class="text-sm text-red-600 dark:text-red-400">
          {{ t('admin.riskCenter.settings.userConflict', { users: conflictUserIds.join(', ') }) }}
        </p>
        <ul v-if="submitted && validationErrors.length" class="space-y-1 text-sm text-red-600 dark:text-red-400" role="alert">
          <li v-for="(message, index) in validationErrors" :key="index">{{ message }}</li>
        </ul>
        <p v-if="saveFailed" class="text-sm text-red-600 dark:text-red-400" role="alert">{{ saveError || t('common.saveFailed') }}</p>
        <p v-if="saved" class="text-sm text-green-700 dark:text-green-400" role="status">{{ t('common.saveSuccess') }}</p>
        <button type="submit" class="btn btn-primary" :disabled="saving">
          {{ saving ? t('common.saving') : t('common.save') }}
        </button>
      </fieldset>
    </form>
  </RiskLoadState>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { getConfig, updateConfig } from '@/api/admin/riskCenter'
import { refusalCategories, type RefusalPenaltyConfig } from '@/types/riskCenter'
import EntityMultiPicker from '@/components/admin/riskCenter/EntityMultiPicker.vue'
import { extractApiErrorMessage } from '@/utils/apiError'
import RiskLoadState from './RiskLoadState.vue'
import RiskPolicyFields from './RiskPolicyFields.vue'
import { createPolicyDraft, invalidPolicyFields, policyPayload, type PolicyDraft } from './riskPolicy'
import { useRiskLabels } from './riskLabels'
import { useRiskQuery } from './useRiskQuery'

type UserPolicyDraft = { id: string; name: string; user_ids: number[]; rule: PolicyDraft }
type SettingsDraft = Pick<RefusalPenaltyConfig, 'enabled' | 'group_mode' | 'group_ids' | 'categories' | 'exempt_user_ids'>
  & { rule: PolicyDraft; user_policies: UserPolicyDraft[] }

const groupModes = ['all', 'include', 'exclude'] as const
const { t } = useI18n()
const { label } = useRiskLabels()
const { data, loading, failed, load } = useRiskQuery(getConfig)
const draft = ref<SettingsDraft | null>(null)
const submitted = ref(false)
const saving = ref(false)
const saveFailed = ref(false)
const saveError = ref('')
const saved = ref(false)

watch(data, config => {
  if (!config) return
  draft.value = {
    enabled: config.enabled,
    rule: createPolicyDraft(config),
    categories: { ...config.categories },
    group_mode: config.group_mode ?? 'all',
    group_ids: [...(config.group_ids ?? [])],
    exempt_user_ids: [...(config.exempt_user_ids ?? [])],
    user_policies: (config.user_policies ?? []).map(policy => ({
      id: policy.id, name: policy.name ?? '', user_ids: [...policy.user_ids], rule: createPolicyDraft(policy),
    })),
  }
}, { flush: 'sync' })

function validUserIds(ids: number[]) {
  return ids.length >= 1 && ids.length <= 1000 && new Set(ids).size === ids.length
    && ids.every(id => Number.isSafeInteger(id) && id > 0)
}

const conflictUserIds = computed(() => {
  const form = draft.value
  if (!form) return []
  const seen = new Set<number>()
  const exempt = new Set(form.exempt_user_ids)
  const conflicts = new Set<number>()
  for (const policy of form.user_policies) {
    for (const id of policy.user_ids) {
      if (seen.has(id) || exempt.has(id)) conflicts.add(id)
      seen.add(id)
    }
  }
  return [...conflicts].sort((a, b) => a - b)
})
const exemptConflict = computed(() => draft.value?.exempt_user_ids.some(id => conflictUserIds.value.includes(id)) ?? false)

function hasUserConflict(policy: UserPolicyDraft) {
  return policy.user_ids.some(id => conflictUserIds.value.includes(id))
}

const validationErrors = computed(() => {
  const form = draft.value
  if (!form) return []
  const errors: string[] = []
  for (const rule of [form.rule, ...form.user_policies.map(policy => policy.rule)]) {
    const invalid = invalidPolicyFields(rule)
    if (invalid.block_durations_minutes) errors.push(t(rule.block_mode === 'fixed'
      ? 'admin.riskCenter.settings.invalidFixedDuration' : 'admin.riskCenter.settings.invalidDurations'))
    if (invalid.disable_after_strikes) errors.push(t('admin.riskCenter.settings.invalidDisableAfter'))
    if (invalid.disable_minutes) errors.push(t('admin.riskCenter.settings.invalidDisableMinutes'))
    if (invalid.count_window_minutes) errors.push(t('admin.riskCenter.settings.invalidCountWindow'))
  }
  if (form.group_mode !== 'all' && form.group_ids.length === 0) errors.push(t('admin.riskCenter.settings.groupRequired'))
  if (form.exempt_user_ids.length > 1000 || form.exempt_user_ids.some(id => !Number.isSafeInteger(id) || id <= 0)) {
    errors.push(t('admin.riskCenter.settings.invalidExemptIds'))
  }
  if (form.user_policies.length > 50) errors.push(t('admin.riskCenter.settings.policyLimit'))
  const ids = new Set<string>()
  for (const policy of form.user_policies) {
    if (!/^[A-Za-z0-9_-]{1,64}$/.test(policy.id) || ids.has(policy.id)) errors.push(t('admin.riskCenter.settings.invalidPolicyId'))
    ids.add(policy.id)
    if (Array.from(policy.name).length > 64) errors.push(t('admin.riskCenter.settings.invalidPolicyName'))
    if (!validUserIds(policy.user_ids)) errors.push(t('admin.riskCenter.settings.invalidPolicyUsers'))
  }
  return [...new Set(errors)]
})

function addPolicy() {
  const form = draft.value
  if (!form || form.user_policies.length >= 50) return
  const suffix = globalThis.crypto?.randomUUID?.() ?? `${Date.now()}-${Math.random().toString(36).slice(2)}`
  form.user_policies.push({
    id: `p${suffix}`, name: '', user_ids: [],
    rule: {
      ...form.rule,
      block_durations_minutes: [...form.rule.block_durations_minutes],
      disable_duration: { ...form.rule.disable_duration },
      count_window: { ...form.rule.count_window },
    },
  })
}

async function save() {
  const form = draft.value
  if (!form || saving.value) return
  submitted.value = true
  saved.value = false
  saveFailed.value = false
  saveError.value = ''
  if (validationErrors.value.length || conflictUserIds.value.length) return

  const payload: RefusalPenaltyConfig = {
    enabled: form.enabled,
    ...policyPayload(form.rule),
    categories: { ...form.categories },
    group_mode: form.group_mode,
    group_ids: form.group_mode === 'all' ? [] : [...form.group_ids],
    exempt_user_ids: [...form.exempt_user_ids],
    user_policies: form.user_policies.map(policy => ({
      id: policy.id, name: policy.name, user_ids: [...policy.user_ids], ...policyPayload(policy.rule),
    })),
  }
  saving.value = true
  try {
    data.value = await updateConfig(payload)
    submitted.value = false
    saved.value = true
  } catch (err) {
    saveError.value = extractApiErrorMessage(err, t('common.saveFailed'))
    saveFailed.value = true
  } finally {
    saving.value = false
  }
}

onMounted(load)
</script>
