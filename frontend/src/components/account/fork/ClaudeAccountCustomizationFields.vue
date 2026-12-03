<template>
  <fieldset :disabled="claudeCustomizationState !== 'ready' || submitting" class="space-y-4 rounded-lg border border-gray-200 p-4 dark:border-dark-600">
    <div>
      <h3 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.customization.accountTitle') }}</h3>
      <p class="input-hint">{{ t('admin.customization.accountHint') }}</p>
      <p v-if="claudeCustomizationState === 'loading'" class="input-hint">{{ t('common.loading') }}</p>
      <p v-else-if="claudeCustomizationState === 'error'" class="input-hint text-amber-600">{{ t('admin.customization.accountLoadFailed') }}</p>
    </div>
    <div class="grid gap-4 sm:grid-cols-2">
      <label>
        <span class="input-label">{{ t('admin.customization.fields.fallback_policy.label') }}</span>
        <select v-model="fallbackPolicy" class="input mt-1 w-full">
          <option :value="null">{{ t('admin.customization.inherit') }}</option>
          <option value="native_passthrough">{{ t('admin.customization.options.native_passthrough') }}</option>
          <option value="strict">{{ t('admin.customization.options.strict') }}</option>
          <option value="fable_native_passthrough">{{ t('admin.customization.options.fable_native_passthrough') }}</option>
        </select>
        <span class="mt-0.5 block text-xs text-gray-500">{{ t('admin.customization.fields.fallback_policy.hint') }}</span>
      </label>
      <label>
        <span class="input-label">{{ t('admin.customization.fields.beta_policy_mode.label') }}</span>
        <select v-model="betaPolicyMode" class="input mt-1 w-full">
          <option :value="null">{{ t('admin.customization.inherit') }}</option>
          <option value="capability_aware">{{ t('admin.customization.options.capability_aware') }}</option>
          <option value="official_strict">{{ t('admin.customization.options.official_strict') }}</option>
          <option value="client_passthrough">{{ t('admin.customization.options.client_passthrough') }}</option>
        </select>
        <span class="mt-0.5 block text-xs text-gray-500">{{ t('admin.customization.fields.beta_policy_mode.hint') }}</span>
      </label>
      <label>
        <span class="input-label">{{ t('admin.customization.fields.unknown_beta_action.label') }}</span>
        <select v-model="unknownBetaAction" class="input mt-1 w-full">
          <option :value="null">{{ t('admin.customization.inherit') }}</option>
          <option value="pass_on_native_only">{{ t('admin.customization.options.pass_on_native_only') }}</option>
          <option value="filter">{{ t('admin.customization.options.filter') }}</option>
          <option value="pass">{{ t('admin.customization.options.pass') }}</option>
        </select>
        <span class="mt-0.5 block text-xs text-gray-500">{{ t('admin.customization.fields.unknown_beta_action.hint') }}</span>
      </label>
    </div>
    <div class="grid gap-3 sm:grid-cols-2">
      <label v-for="{ key, model } in booleanOverrides" :key="key">
        <span class="input-label">{{ t(`admin.customization.fields.${key}.label`) }}</span>
        <select v-model="model.value" class="input mt-1 w-full">
          <option :value="null">{{ t('admin.customization.inherit') }}</option>
          <option :value="true">{{ t('common.enabled') }}</option>
          <option :value="false">{{ t('common.disabled') }}</option>
        </select>
        <span class="mt-0.5 block text-xs text-gray-500">{{ t(`admin.customization.fields.${key}.hint`) }}</span>
      </label>
    </div>
    <OfficialAlignmentCard
      v-if="alignmentFields.length && claudeCustomizationState === 'ready'" mode="account"
      class="border-t border-gray-200 pt-4 dark:border-dark-600"
      :fields="alignmentFields" :account-type="accountType" :ignored-overrides="ignoredOverrides" :model-value="alignmentOverrides" :global-values="alignmentGlobal"
      :hits="alignmentHits" :disabled="submitting" @update:model-value="emit('update-overrides', $event)"
    />
  </fieldset>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { AccountType } from '@/types'
import type { AlignmentHitCounts, ClaudeCustomizationField } from '@/api/admin/settings'
import OfficialAlignmentCard from '@/components/admin/customization/OfficialAlignmentCard.vue'
import {
  claudeBooleanOverrideKeys,
  type ClaudeCustomizationState,
  type ClaudeOverrides
} from './useClaudeAccountCustomization'

const props = defineProps<{
  accountType: AccountType
  submitting: boolean
  claudeCustomizationState: ClaudeCustomizationState
  overrides: ClaudeOverrides
  alignmentFields: ClaudeCustomizationField[]
  ignoredOverrides: string[]
  alignmentGlobal: Record<string, string>
  alignmentHits?: Record<string, AlignmentHitCounts> | null
}>()
const emit = defineEmits<{ 'update-overrides': [changes: ClaudeOverrides] }>()
const { t } = useI18n()

function overrideModel(key: string) {
  return computed({
    get: () => props.overrides[key],
    set: (value) => emit('update-overrides', { [key]: value })
  })
}

const fallbackPolicy = overrideModel('fallback_policy')
const betaPolicyMode = overrideModel('beta_policy_mode')
const unknownBetaAction = overrideModel('unknown_beta_action')
const booleanOverrides = claudeBooleanOverrideKeys.map(key => ({ key, model: overrideModel(key) }))

const alignmentOverrides = computed<Record<string, string | null>>(() => Object.fromEntries(
  props.alignmentFields.map(({ key }) => {
    const value = props.overrides[key]
    return [key, typeof value === 'string' ? value : null]
  })
))
</script>
