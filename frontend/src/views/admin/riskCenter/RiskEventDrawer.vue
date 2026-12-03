<template>
  <BaseDialog
    :show="Boolean(event)"
    :title="t('admin.riskCenter.events.drawerTitle')"
    width="wide"
    overlay-class="risk-center-event-drawer"
    :show-close-button="false"
    close-on-click-outside
    @close="$emit('close')"
  >
    <dl v-if="event" class="divide-y divide-gray-100 text-sm dark:divide-dark-700">
      <div class="py-3">
        <dt class="font-medium">{{ t('admin.riskCenter.events.requestId') }}</dt>
        <dd class="mt-1 flex flex-wrap items-center gap-2">
          <code class="select-all break-all">{{ event.request_id || '—' }}</code>
          <button
            v-if="event.request_id"
            type="button"
            class="btn btn-secondary btn-sm"
            data-test="copy-request-id"
            @click="copyToClipboard(event.request_id)"
          >{{ t('common.copy') }}</button>
        </dd>
      </div>
      <div v-for="field in fields" :key="field.key" class="py-3">
        <dt class="font-medium">{{ field.label }}</dt>
        <dd class="mt-1 whitespace-pre-wrap break-words text-gray-600 dark:text-gray-300">{{ field.value ?? '—' }}</dd>
      </div>
    </dl>
    <template #footer>
      <button type="button" class="btn btn-secondary" @click="$emit('close')">{{ t('common.close') }}</button>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { useClipboard } from '@/composables/useClipboard'
import type { RefusalEvent } from '@/types/riskCenter'
import { formatDateTime } from '@/utils/format'
import { useRiskLabels } from './riskLabels'

const props = defineProps<{ event: RefusalEvent | null }>()
defineEmits<{ close: [] }>()
const { t } = useI18n()
const { label } = useRiskLabels()
const { copyToClipboard } = useClipboard()

const fields = computed(() => {
  const event = props.event
  if (!event) return []
  const action = label('actions', event.action)
  return [
    { key: 'time', label: t('admin.riskCenter.fields.createdAt'), value: formatDateTime(event.created_at) },
    { key: 'category', label: t('admin.riskCenter.fields.category'), value: label('categories', event.category) },
    { key: 'explanation', label: t('admin.riskCenter.events.explanation'), value: event.explanation || null },
    { key: 'ip', label: t('admin.riskCenter.events.clientIp'), value: event.client_ip || null },
    { key: 'ua', label: t('admin.riskCenter.events.userAgent'), value: event.user_agent || null },
    { key: 'endpoint', label: t('admin.riskCenter.events.endpoint'), value: event.inbound_endpoint || null },
    { key: 'counted', label: t('admin.riskCenter.fields.counted'), value: event.counted ? t('common.yes') : t('common.no') },
    { key: 'strike', label: t('admin.riskCenter.fields.strikeNumber'), value: event.strike_no },
    { key: 'action', label: t('admin.riskCenter.fields.action'), value: event.penalty_id == null ? action : `${action} · #${event.penalty_id}` },
    { key: 'reason', label: t('admin.riskCenter.events.notCountedReason'), value: label('reasons', event.not_counted_reason) },
  ]
})
</script>

<style scoped>
:global(.modal-overlay.risk-center-event-drawer) {
  align-items: stretch;
  justify-content: flex-end;
  padding: 0;
}

:global(.risk-center-event-drawer .modal-content) {
  max-width: 36rem;
  max-height: none;
  border-radius: 0;
}

@media (prefers-reduced-motion: no-preference) {
  :global(.risk-center-event-drawer.modal-enter-from .modal-content),
  :global(.risk-center-event-drawer.modal-leave-to .modal-content) {
    transform: translateX(100%);
  }
}
</style>
