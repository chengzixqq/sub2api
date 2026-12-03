<template>
  <div class="card" data-testid="failure-billing-settings">
    <div
      class="border-b border-gray-100 px-6 py-4 dark:border-dark-700"
    >
      <h2 class="text-lg font-semibold text-gray-900 dark:text-white">
        {{ t("admin.settings.failureBilling.title") }}
      </h2>
      <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">
        {{ t("admin.settings.failureBilling.description") }}
      </p>
    </div>
    <div class="space-y-5 p-6">
      <div class="flex items-center justify-between gap-4">
        <div>
          <label class="font-medium text-gray-900 dark:text-white">
            {{ t("admin.settings.failureBilling.upstreamUsageOnly") }}
          </label>
          <p class="text-sm text-gray-500 dark:text-gray-400">
            {{ t("admin.settings.failureBilling.upstreamUsageOnlyHint") }}
          </p>
          <p
            v-if="!isOwner"
            class="mt-1 text-xs text-gray-400 dark:text-gray-500"
          >
            {{ t("admin.settings.failureBilling.ownerOnly") }}
          </p>
        </div>
        <Toggle
          v-model="upstreamUsageOnly"
          :disabled="!isOwner"
          :aria-label="t('admin.settings.failureBilling.upstreamUsageOnly')"
          data-testid="failure-billing-upstream-usage-only"
        />
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from "vue-i18n";
import Toggle from "@/components/common/Toggle.vue";

defineProps<{ isOwner: boolean }>();
const upstreamUsageOnly = defineModel<boolean>({ required: true });
const { t } = useI18n();
</script>
