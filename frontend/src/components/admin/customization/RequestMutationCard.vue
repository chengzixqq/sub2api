<template>
  <section :aria-labelledby="id + '-title'" class="min-w-0">
    <h3 :id="id + '-title'" class="flex items-center gap-2 text-sm font-semibold text-gray-900 dark:text-white">
      <Icon name="sync" size="sm" class="text-primary-500" />
      {{ t('admin.customization.mutation.title') }}
    </h3>
    <p class="mt-1 max-w-3xl text-sm text-gray-500 dark:text-gray-400">{{ t('admin.customization.mutation.description') }}</p>

    <p v-if="!fields.length" class="mt-3 text-sm text-gray-600 dark:text-gray-300" data-mutation-empty>
      {{ t('admin.customization.mutation.none') }}
    </p>
    <div v-else class="mt-2 divide-y divide-gray-100 dark:divide-dark-700/50">
      <div v-for="field in fields" :key="field.key" :data-mutation-field="field.key" class="flex items-start justify-between gap-6 py-4">
        <div class="min-w-0 flex-1">
          <label :for="id + field.key" class="text-sm font-medium text-gray-700 dark:text-gray-300">
            {{ t(`admin.customization.fields.${field.key}.label`) }}
          </label>
          <dl :id="id + field.key + '-notes'" class="mt-1.5 max-w-3xl space-y-1.5 text-xs leading-5 text-gray-500 dark:text-gray-400">
            <div v-for="note in field.notes" :key="note" :data-note="note" class="sm:grid sm:grid-cols-[6.5rem_minmax(0,1fr)] sm:gap-x-3">
              <dt class="font-medium text-gray-700 dark:text-gray-300">{{ t(`admin.customization.mutation.noteLabels.${note}`) }}</dt>
              <dd class="break-words">{{ t(`admin.customization.fields.${field.key}.${note}`) }}</dd>
            </div>
          </dl>
        </div>
        <Toggle
          :id="id + field.key"
          :model-value="modelValue[field.key] === true"
          :disabled="disabled"
          :aria-label="t(`admin.customization.fields.${field.key}.label`)"
          :aria-describedby="id + field.key + '-notes'"
          class="mt-0.5"
          @update:model-value="emit('change', field.key, $event)"
        />
      </div>
    </div>

    <div v-if="repairs.length" class="pt-1 text-xs">
      <button
        type="button" class="inline-flex items-center gap-1 text-primary-600 hover:underline dark:text-primary-400"
        :aria-expanded="repairsOpen" :aria-controls="repairsOpen ? id + '-repairs' : undefined" data-repairs-toggle
        @click="repairsOpen = !repairsOpen"
      >
        <Icon name="chevronDown" size="xs" :class="{ 'rotate-180': repairsOpen }" />
        {{ t('admin.customization.mutation.repairsToggle') }}
      </button>
      <div v-if="repairsOpen" :id="id + '-repairs'" class="mt-2 max-w-3xl leading-5 text-gray-600 dark:text-gray-300">
        <p>{{ t('admin.customization.mutation.repairsIntro') }}</p>
        <ul class="mt-1 list-disc space-y-1 break-words pl-5">
          <li v-for="(item, index) in repairs" :key="index">{{ rt(item) }}</li>
        </ul>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, useId } from 'vue'
import { useI18n } from 'vue-i18n'
import type { CustomizationProvider, RequestMutationKey } from '@/api/admin/settings'
import Toggle from '@/components/common/Toggle.vue'
import Icon from '@/components/icons/Icon.vue'
import type { RequestMutationField } from './requestMutation'

const props = defineProps<{
  provider: CustomizationProvider
  fields: readonly RequestMutationField[]
  modelValue: Partial<Record<RequestMutationKey, boolean>>
  disabled?: boolean
}>()
const emit = defineEmits<{ change: [key: RequestMutationKey, value: boolean] }>()
const { t, te, tm, rt } = useI18n()
const id = useId()
const repairsOpen = ref(false)

// Corruption fixes that ship without a switch, listed so an upgrade from 0.2.26 is explainable.
const repairs = computed(() => {
  const path = `admin.customization.mutation.repairs.${props.provider}`
  return te(path + '.0') ? tm(path) : []
})
</script>
