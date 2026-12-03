<template>
  <div class="flex items-center justify-between gap-4 border-t border-gray-200 pt-4 dark:border-dark-600">
    <div>
      <label class="input-label mb-0">{{ t('admin.accounts.authorizedOnly') }}</label>
      <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.authorizedOnlyHint') }}</p>
    </div>
    <Toggle v-model="authorizedOnly" data-testid="account-dispatch-scope" :aria-label="t('admin.accounts.authorizedOnly')" />
  </div>

</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import Toggle from '@/components/common/Toggle.vue'

const { t } = useI18n()
const authorizedOnly = defineModel<boolean>({ required: true })
</script>
