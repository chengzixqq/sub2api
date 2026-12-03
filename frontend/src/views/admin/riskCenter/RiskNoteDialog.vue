<template>
  <BaseDialog
    :show="Boolean(action)"
    :title="title"
    :show-close-button="false"
    :close-on-escape="!saving"
    @close="close"
  >
    <div v-if="action" class="space-y-3">
      <p class="break-words text-sm font-medium">{{ action.user }}</p>
      <p v-if="action.kind === 'lift'" class="text-sm text-gray-500 dark:text-gray-400">
        {{ action.penaltyKind === 'disable'
          ? t('admin.riskCenter.penalties.liftDisableHint')
          : t('admin.riskCenter.penalties.liftBlockHint') }}
      </p>
      <label class="block">
        <span class="input-label">{{ t('admin.riskCenter.penalties.note') }}</span>
        <textarea
          v-model="note"
          class="input"
          rows="3"
          required
          :disabled="saving"
          :aria-invalid="trimmedNote.length > 0 && !valid"
          :aria-describedby="hintId"
        />
      </label>
      <p :id="hintId" class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.penalties.noteHint') }}</p>
      <p v-if="failed" role="alert" class="text-sm text-red-600 dark:text-red-400">
        {{ t('admin.riskCenter.penalties.actionFailed') }}
      </p>
    </div>
    <template #footer>
      <button type="button" class="btn btn-secondary" :disabled="saving" @click="close">{{ t('common.cancel') }}</button>
      <button
        type="button"
        data-test="confirm-note"
        class="btn btn-primary"
        :disabled="!valid || saving"
        @click="submit"
      >{{ saving ? t('common.processing') : title }}</button>
    </template>
  </BaseDialog>
</template>

<script lang="ts">
import type { PenaltyKind } from '@/types/riskCenter'

export type RiskNoteAction =
  | { kind: 'lift'; id: number; user: string; penaltyKind: PenaltyKind }
  | { kind: 'reset'; id: number; user: string }
</script>

<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { liftPenalty, resetStrikes } from '@/api/admin/riskCenter'
import { useAppStore } from '@/stores/app'

const props = defineProps<{ action: RiskNoteAction | null }>()
const emit = defineEmits<{ close: []; completed: [] }>()
const { t } = useI18n()
const appStore = useAppStore()
const hintId = useId()
const note = ref('')
const saving = ref(false)
const failed = ref(false)
const trimmedNote = computed(() => note.value.trim())
const valid = computed(() => trimmedNote.value.length > 0 && Array.from(trimmedNote.value).length <= 500)
const title = computed(() => props.action?.kind === 'reset'
  ? t('admin.riskCenter.penalties.reset')
  : t('admin.riskCenter.penalties.lift'))

watch(() => props.action, () => {
  note.value = ''
  failed.value = false
})

function close() {
  if (!saving.value) emit('close')
}

async function submit() {
  const action = props.action
  if (!action || !valid.value || saving.value) return
  const lift = action.kind === 'lift'
  saving.value = true
  failed.value = false
  try {
    if (lift) await liftPenalty(action.id, trimmedNote.value)
    else await resetStrikes(action.id, trimmedNote.value)
    appStore.showSuccess(lift ? t('admin.riskCenter.penalties.lifted') : t('admin.riskCenter.penalties.strikesReset'))
    emit('completed')
  } catch {
    failed.value = true
  } finally {
    saving.value = false
  }
}
</script>
