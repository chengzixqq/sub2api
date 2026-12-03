<template>
  <div v-if="failed" class="card flex flex-wrap items-center justify-between gap-3 p-4" role="alert">
    <p class="text-sm text-red-600 dark:text-red-400">{{ t('admin.riskCenter.loadFailed') }}</p>
    <button type="button" class="btn btn-secondary btn-sm" @click="$emit('retry')">
      {{ t('common.retry') }}
    </button>
  </div>
  <p v-else-if="loading" class="card p-4 text-sm text-gray-500 dark:text-gray-400" role="status">
    {{ t('common.loading') }}
  </p>
  <slot v-else />
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'

defineProps<{ loading: boolean; failed: boolean }>()
defineEmits<{ retry: [] }>()
const { t } = useI18n()
</script>
