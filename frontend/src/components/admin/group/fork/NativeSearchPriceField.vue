<template>
  <div class="mt-3">
    <label :for="inputId" class="input-label">{{ t("admin.groups.explicitPricing.nativeSearchPrice") }}</label>
    <input
      :id="inputId"
      v-model.number="price"
      type="number"
      step="0.000001"
      min="0"
      class="input"
      :data-testid="inputId"
    />
    <p class="input-hint">{{ t("admin.groups.explicitPricing.nativeSearchHint") }}</p>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from "vue-i18n";

defineProps<{ inputId: string }>();
const price = defineModel<number | "" | null>({ required: true });
const { t } = useI18n();
</script>
