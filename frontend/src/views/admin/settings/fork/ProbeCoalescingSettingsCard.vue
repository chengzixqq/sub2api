<template>
  <div class="card" data-testid="probe-coalescing-settings">
    <div class="border-b border-gray-100 px-6 py-4 dark:border-dark-700">
      <h2 class="text-lg font-semibold text-gray-900 dark:text-white">
        {{ localText('探针合并', 'Probe coalescing') }}
      </h2>
      <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">
        {{ localText('仅合并严格识别的非流式算术探针；用户请求仍逐笔鉴权和计费。默认影子模式不会改变响应。当前 active 仅适用于单实例或单活部署。', 'Coalesce only strict non-stream arithmetic probes. User authentication and billing remain per request. Shadow mode is the safe default. Active mode currently requires a single active instance.') }}
      </p>
    </div>
    <div class="space-y-5 p-6">
      <div>
        <label class="input-label">{{ localText('运行模式', 'Mode') }}</label>
        <select v-model="mode" class="input mt-1.5 max-w-md">
          <option value="shadow">{{ localText('影子：只记录，不合并', 'Shadow: observe only') }}</option>
          <option value="active">{{ localText('启用：合并上游探针', 'Active: coalesce upstream probes') }}</option>
          <option value="off">{{ localText('关闭', 'Off') }}</option>
        </select>
      </div>
      <div class="grid gap-4 sm:grid-cols-3">
        <div>
          <label class="input-label">{{ localText('窗口（秒）', 'Window (seconds)') }}</label>
          <input v-model.number="windowSeconds" type="number" min="1" max="3600" class="input mt-1.5" />
        </div>
        <div>
          <label class="input-label">{{ localText('首领超时（秒）', 'Leader timeout (seconds)') }}</label>
          <input v-model.number="leaderTimeoutSeconds" type="number" min="1" max="60" class="input mt-1.5" />
        </div>
        <div>
          <label class="input-label">{{ localText('每窗口尝试次数', 'Attempts per window') }}</label>
          <input v-model.number="attemptBudget" type="number" min="1" max="64" class="input mt-1.5" />
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import type { ProbeCoalescingMode } from "@/api/admin/settings";

defineProps<{ localText: (zh: string, en: string) => string }>();
const mode = defineModel<ProbeCoalescingMode>("mode", { required: true });
const windowSeconds = defineModel<number | "">("windowSeconds", { required: true });
const leaderTimeoutSeconds = defineModel<number | "">("leaderTimeoutSeconds", { required: true });
const attemptBudget = defineModel<number | "">("attemptBudget", { required: true });
</script>
