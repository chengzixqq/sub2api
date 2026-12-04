<template>
  <RiskLoadState :loading="loading" :failed="failed" @retry="load">
    <form v-if="draft" class="card max-w-4xl p-4 sm:p-6" novalidate @submit.prevent="save">
      <fieldset :disabled="saving" class="space-y-6">
        <div class="grid gap-4 sm:grid-cols-2">
          <label class="flex items-center gap-2 text-sm font-medium">
            <input v-model="draft.enabled" type="checkbox" class="rounded border-gray-300 text-primary-600" />
            {{ t('admin.riskCenter.settings.enabled') }}
          </label>
          <label>
            <span class="input-label">{{ t('admin.riskCenter.settings.blockScope') }}</span>
            <select v-model="draft.block_scope" name="block_scope" class="input">
              <option v-for="scope in penaltyScopes" :key="scope" :value="scope">{{ label('scopes', scope) }}</option>
            </select>
          </label>
        </div>

        <fieldset class="space-y-3 border-t border-gray-100 pt-4 dark:border-dark-700">
          <legend class="pr-2 text-sm font-semibold">{{ t('admin.riskCenter.settings.durations') }}</legend>
          <p class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.durationsHint') }}</p>
          <div v-for="(_, index) in draft.block_durations_minutes" :key="index" class="flex flex-wrap items-end gap-2">
            <label class="w-40">
              <span class="input-label">{{ t('admin.riskCenter.settings.duration', { strike: index + 1 }) }}</span>
              <input
                v-model="draft.block_durations_minutes[index]"
                name="block_durations_minutes"
                type="number"
                min="1"
                max="10080"
                step="1"
                required
                class="input"
                :aria-invalid="submitted && !inRange(draft.block_durations_minutes[index], 10080)"
              />
            </label>
            <button
              type="button"
              class="btn btn-secondary"
              data-test="remove-duration"
              :disabled="draft.block_durations_minutes.length <= 1"
              :aria-label="t('admin.riskCenter.settings.removeDuration', { strike: index + 1 })"
              @click="draft.block_durations_minutes.splice(index, 1)"
            >{{ t('common.remove') }}</button>
          </div>
          <button
            type="button"
            class="btn btn-secondary btn-sm"
            data-test="add-duration"
            :disabled="draft.block_durations_minutes.length >= 20"
            @click="draft.block_durations_minutes.push('')"
          >{{ t('admin.riskCenter.settings.addDuration') }}</button>
        </fieldset>

        <div class="grid gap-4 border-t border-gray-100 pt-4 dark:border-dark-700 sm:grid-cols-3">
          <label v-for="field in numericFields" :key="field.key">
            <span class="input-label">{{ t(field.title) }}</span>
            <input
              v-model="draft[field.key]"
              :name="field.key"
              type="number"
              min="1"
              :max="field.max"
              step="1"
              required
              class="input"
              :aria-invalid="submitted && !inRange(draft[field.key], field.max)"
            />
          </label>
        </div>

        <fieldset class="border-t border-gray-100 pt-4 dark:border-dark-700">
          <legend class="pr-2 text-sm font-semibold">{{ t('admin.riskCenter.settings.countedCategories') }}</legend>
          <div class="grid gap-3 sm:grid-cols-2">
            <label v-for="category in refusalCategories" :key="category" class="flex items-center gap-2 text-sm">
              <input
                v-model="draft.categories[category]"
                :name="`category_${category}`"
                type="checkbox"
                class="rounded border-gray-300 text-primary-600"
              />
              {{ label('categories', category) }}
            </label>
          </div>
        </fieldset>

        <fieldset class="space-y-3 border-t border-gray-100 pt-4 dark:border-dark-700">
          <legend class="pr-2 text-sm font-semibold">{{ t('admin.riskCenter.settings.groupMode') }}</legend>
          <label v-for="mode in groupModes" :key="mode" class="flex items-center gap-2 text-sm">
            <input v-model="draft.group_mode" type="radio" name="group_mode" :value="mode" />
            {{ t(`admin.riskCenter.settings.groupModes.${mode}`) }}
          </label>
          <EntityMultiPicker v-if="draft.group_mode !== 'all'" v-model="draft.group_ids" kind="group" data-test="group-picker" />
          <p class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.disableAccountHint') }}</p>
        </fieldset>

        <div class="space-y-2 border-t border-gray-100 pt-4 dark:border-dark-700">
          <span class="input-label">{{ t('admin.riskCenter.settings.exemptIds') }}</span>
          <EntityMultiPicker v-model="draft.exempt_user_ids" kind="user" />
        </div>

        <ul v-if="submitted && validationErrors.length" class="space-y-1 text-sm text-red-600 dark:text-red-400" role="alert">
          <li v-for="message in validationErrors" :key="message">{{ message }}</li>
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
import { penaltyScopes, refusalCategories, type RefusalPenaltyConfig } from '@/types/riskCenter'
import RiskLoadState from './RiskLoadState.vue'
import EntityMultiPicker from '@/components/admin/riskCenter/EntityMultiPicker.vue'
import { useRiskLabels } from './riskLabels'
import { useRiskQuery } from './useRiskQuery'
import { extractApiErrorMessage } from '@/utils/apiError'

const groupModes = ['all', 'include', 'exclude'] as const
const numericFields = [
  { key: 'disable_after_strikes', title: 'admin.riskCenter.settings.disableAfter', max: 100 },
  { key: 'disable_hours', title: 'admin.riskCenter.settings.disableHours', max: 8760 },
  { key: 'count_window_hours', title: 'admin.riskCenter.settings.countWindow', max: 8760 },
] as const
type NumberField = typeof numericFields[number]['key']
type NumberInput = number | string
type SettingsDraft = Omit<RefusalPenaltyConfig, NumberField | 'block_durations_minutes'>
  & Record<NumberField, NumberInput>
  & { block_durations_minutes: NumberInput[] }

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
    block_scope: config.block_scope,
    block_durations_minutes: [...config.block_durations_minutes],
    disable_after_strikes: config.disable_after_strikes,
    disable_hours: config.disable_hours,
    count_window_hours: config.count_window_hours,
    categories: { ...config.categories },
    group_mode: config.group_mode ?? 'all',
    group_ids: [...(config.group_ids ?? [])],
    exempt_user_ids: [...(config.exempt_user_ids ?? [])],
  }
}, { flush: 'sync' })

function inRange(value: NumberInput, max: number) {
  return typeof value === 'number' && Number.isInteger(value) && value >= 1 && value <= max
}

const validationErrors = computed(() => {
  const form = draft.value
  if (!form) return []
  const errors: string[] = []
  const durations = form.block_durations_minutes
  if (durations.length < 1 || durations.length > 20 || durations.some(value => !inRange(value, 10080))) {
    errors.push(t('admin.riskCenter.settings.invalidDurations'))
  }
  for (const field of numericFields) {
    if (!inRange(form[field.key], field.max)) {
      errors.push(t('admin.riskCenter.settings.invalidNumber', { field: t(field.title), max: field.max }))
    }
  }
  if (form.group_mode !== 'all' && form.group_ids.length === 0) errors.push(t('admin.riskCenter.settings.groupRequired'))
  return errors
})

async function save() {
  const form = draft.value
  if (!form || saving.value) return
  submitted.value = true
  saved.value = false
  saveFailed.value = false
  saveError.value = ''
  if (validationErrors.value.length) return

  const payload: RefusalPenaltyConfig = {
    enabled: form.enabled,
    block_scope: form.block_scope,
    block_durations_minutes: form.block_durations_minutes.map(Number),
    disable_after_strikes: Number(form.disable_after_strikes),
    disable_hours: Number(form.disable_hours),
    count_window_hours: Number(form.count_window_hours),
    categories: { ...form.categories },
    group_mode: form.group_mode,
    group_ids: form.group_mode === 'all' ? [] : [...form.group_ids],
    exempt_user_ids: [...form.exempt_user_ids],
  }
  saving.value = true
  try {
    data.value = await updateConfig(payload)
    submitted.value = false
    saved.value = true
  } catch (err) {
    // Show the server's validation message (for example an unknown group or an invalid exemption list).
    saveError.value = extractApiErrorMessage(err, t('common.saveFailed'))
    saveFailed.value = true
  } finally {
    saving.value = false
  }
}

onMounted(load)
</script>
