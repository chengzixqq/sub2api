<template>
  <AppLayout>
    <div class="space-y-5">
      <header class="lg:hidden">
        <h1 class="text-2xl font-semibold text-gray-900 dark:text-white">{{ t('admin.riskCenter.title') }}</h1>
        <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskCenter.description') }}</p>
      </header>

      <nav
        class="flex flex-wrap gap-x-2 gap-y-1 border-b border-gray-200 dark:border-dark-700"
        :aria-label="t('admin.riskCenter.title')"
      >
        <RouterLink
          v-for="tab in tabs"
          :key="tab"
          :to="{ name: 'AdminRiskCenter', query: tab === 'overview' ? {} : tab === 'profile' && userId !== null
            ? profileLocation(userId).query
            : { tab } }"
          :aria-current="activeTab === tab ? 'page' : undefined"
          class="border-b-2 px-3 py-2 text-sm font-medium focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary-500"
          :class="activeTab === tab
            ? 'border-primary-500 text-primary-700 dark:text-primary-400'
            : 'border-transparent text-gray-600 hover:text-gray-900 dark:text-gray-400 dark:hover:text-white'"
        >{{ t(`admin.riskCenter.tabs.${tab}`) }}</RouterLink>
      </nav>

      <OverviewTab v-if="activeTab === 'overview'" />
      <ActivePenaltiesTab v-else-if="activeTab === 'active'" />
      <PenaltyHistoryTab v-else-if="activeTab === 'history'" />
      <RefusalEventsTab v-else-if="activeTab === 'events'" />
      <UserProfileTab v-else-if="activeTab === 'profile'" :user-id="userId" @select-user="selectUser" />
      <SettingsTab v-else />
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import OverviewTab from './OverviewTab.vue'
import ActivePenaltiesTab from './ActivePenaltiesTab.vue'
import PenaltyHistoryTab from './PenaltyHistoryTab.vue'
import RefusalEventsTab from './RefusalEventsTab.vue'
import UserProfileTab from './UserProfileTab.vue'
import SettingsTab from './SettingsTab.vue'
import { parseRiskId, profileLocation } from './riskLabels'

const tabs = ['overview', 'active', 'history', 'events', 'profile', 'settings'] as const
const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const activeTab = computed(() => tabs.find(tab => tab === route.query.tab) ?? 'overview')
const userId = computed(() => parseRiskId(route.query.user_id))

function selectUser(id: number) {
  void router.push(profileLocation(id))
}
</script>
