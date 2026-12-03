<template>
  <button
    data-testid="group-account-policies"
    @click="$emit('open')"
    class="flex flex-col items-center gap-0.5 rounded-lg p-1.5 text-gray-500 transition-colors hover:bg-gray-100 hover:text-emerald-600 dark:hover:bg-dark-700 dark:hover:text-emerald-400"
  >
    <Icon name="shield" size="sm" />
    <span class="text-xs">{{ t("admin.groups.accountPolicies") }}</span>
  </button>

</template>

<script setup lang="ts">
import { useI18n } from "vue-i18n";
import Icon from "@/components/icons/Icon.vue";

defineEmits<{ open: [] }>();
const { t } = useI18n();
</script>
