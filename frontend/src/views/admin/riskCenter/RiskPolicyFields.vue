<template>
  <div class="space-y-4">
    <label class="block sm:max-w-xs">
      <span class="input-label">{{ t('admin.riskCenter.settings.blockScope') }}</span>
      <select v-model="draft.block_scope" name="block_scope" class="input">
        <option v-for="scope in penaltyScopes" :key="scope" :value="scope">{{ label('scopes', scope) }}</option>
      </select>
    </label>

    <fieldset class="space-y-3">
      <legend class="input-label">{{ t('admin.riskCenter.settings.blockMode') }}</legend>
      <div class="flex flex-wrap gap-4">
        <label v-for="mode in blockModes" :key="mode" class="flex items-center gap-2 text-sm">
          <input :checked="draft.block_mode === mode" type="radio" :name="`${prefix}-block_mode`" :value="mode" @change="setMode(mode)" />
          {{ t(`admin.riskCenter.settings.blockModes.${mode}`) }}
        </label>
      </div>
      <p v-if="draft.block_mode === 'ladder'" class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.settings.durationsHint') }}</p>
      <div v-for="(_, index) in draft.block_durations_minutes" :key="index" class="flex flex-wrap items-end gap-2">
        <label class="w-40">
          <span class="input-label">{{ draft.block_mode === 'fixed'
            ? t('admin.riskCenter.settings.fixedDuration')
            : t('admin.riskCenter.settings.duration', { strike: index + 1 }) }}</span>
          <input
            v-model="draft.block_durations_minutes[index]"
            name="block_durations_minutes"
            type="number"
            min="1"
            max="10080"
            step="1"
            required
            class="input"
            :aria-invalid="submitted && errors.block_durations_minutes"
          />
        </label>
        <button
          v-if="draft.block_mode === 'ladder'"
          type="button"
          class="btn btn-secondary"
          data-test="remove-duration"
          :disabled="draft.block_durations_minutes.length <= 1"
          :aria-label="t('admin.riskCenter.settings.removeDuration', { strike: index + 1 })"
          @click="draft.block_durations_minutes.splice(index, 1)"
        >{{ t('common.remove') }}</button>
      </div>
      <button
        v-if="draft.block_mode === 'ladder'"
        type="button"
        class="btn btn-secondary btn-sm"
        data-test="add-duration"
        :disabled="draft.block_durations_minutes.length >= 20"
        @click="draft.block_durations_minutes.push('')"
      >{{ t('admin.riskCenter.settings.addDuration') }}</button>
    </fieldset>

    <label class="flex items-center gap-2 text-sm font-medium">
      <input v-model="draft.disable_enabled" name="disable_enabled" type="checkbox" class="rounded border-gray-300 text-primary-600" />
      {{ t('admin.riskCenter.settings.disableEnabled') }}
    </label>
    <div v-if="draft.disable_enabled" class="space-y-4">
      <label class="flex flex-wrap items-center gap-2 text-sm">
        <span>{{ t('admin.riskCenter.settings.disableAfterPrefix') }}</span>
        <input
          v-model="draft.disable_after_strikes"
          name="disable_after_strikes"
          type="number"
          min="1"
          max="100"
          step="1"
          required
          class="input w-24"
          :aria-invalid="submitted && errors.disable_after_strikes"
        />
        <span>{{ t('admin.riskCenter.settings.disableAfterSuffix') }}</span>
      </label>
      <div class="flex flex-wrap items-end gap-2">
        <label class="w-40">
          <span class="input-label">{{ t('admin.riskCenter.settings.disableDuration') }}</span>
          <input
            v-model="draft.disable_duration.value"
            name="disable_minutes"
            type="number"
            min="1"
            :max="Math.floor(525600 / durationUnits[draft.disable_duration.unit])"
            step="1"
            required
            class="input"
            :aria-invalid="submitted && errors.disable_minutes"
          />
        </label>
        <select v-model="draft.disable_duration.unit" name="disable_unit" class="input w-28" :aria-label="t('admin.riskCenter.settings.disableUnit')">
          <option v-for="(_, unit) in durationUnits" :key="unit" :value="unit">{{ t(`admin.riskCenter.settings.units.${unit}`) }}</option>
        </select>
      </div>
    </div>
    <div class="flex flex-wrap items-end gap-2">
      <label class="w-40">
        <span class="input-label">{{ t('admin.riskCenter.settings.countWindow') }}</span>
        <input
          v-model="draft.count_window.value"
          name="count_window_minutes"
          type="number"
          min="1"
          :max="Math.floor(525600 / durationUnits[draft.count_window.unit])"
          step="1"
          required
          class="input"
          :aria-invalid="submitted && errors.count_window_minutes"
        />
      </label>
      <select v-model="draft.count_window.unit" name="count_window_unit" class="input w-28" :aria-label="t('admin.riskCenter.settings.countWindowUnit')">
        <option v-for="(_, unit) in durationUnits" :key="unit" :value="unit">{{ t(`admin.riskCenter.settings.units.${unit}`) }}</option>
      </select>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { penaltyScopes, type RefusalPenaltyRule } from '@/types/riskCenter'
import { useRiskLabels } from './riskLabels'
import { durationUnits, invalidPolicyFields, type PolicyDraft } from './riskPolicy'

const draft = defineModel<PolicyDraft>({ required: true })
defineProps<{ prefix: string; submitted: boolean }>()
const { t } = useI18n()
const { label } = useRiskLabels()
const blockModes = ['fixed', 'ladder'] as const
const errors = computed(() => invalidPolicyFields(draft.value))

function setMode(mode: RefusalPenaltyRule['block_mode']) {
  draft.value.block_mode = mode
  if (mode === 'fixed') draft.value.block_durations_minutes = draft.value.block_durations_minutes.slice(0, 1)
}
</script>
