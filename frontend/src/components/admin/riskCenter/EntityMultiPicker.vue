<template>
  <div class="space-y-2">
    <div class="flex flex-wrap gap-2">
      <span v-for="id in modelValue" :key="id" class="inline-flex items-center gap-1 rounded bg-gray-100 px-2 py-1 text-sm dark:bg-dark-700">
        {{ selectedLabel(id) }}
        <button type="button" :data-remove="id" :aria-label="t('admin.riskCenter.settings.removeSelection', { item: selectedLabel(id) })" @click="remove(id)">×</button>
      </span>
    </div>
    <p v-if="resolutionLoading" class="text-sm text-gray-500" role="status">{{ t('admin.riskCenter.settings.searchLoading') }}</p>
    <p v-if="resolutionFailed" class="text-sm text-red-600" role="alert">{{ t('admin.riskCenter.settings.resolveError') }}</p>
    <div class="relative">
      <input
        v-model="query"
        class="input"
        type="text"
        role="combobox"
        aria-autocomplete="list"
        :aria-label="t(kind === 'user' ? 'admin.riskCenter.settings.searchUsers' : 'admin.riskCenter.settings.searchGroups')"
        :aria-expanded="open && !!query.trim()"
        :aria-controls="listId"
        :aria-activedescendant="activeIndex >= 0 && results[activeIndex] ? `${listId}-${results[activeIndex].id}` : undefined"
        :placeholder="t(kind === 'user' ? 'admin.riskCenter.settings.searchUsers' : 'admin.riskCenter.settings.searchGroups')"
        @focus="open = true"
        @blur="open = false"
        @keydown.down.prevent="move(1)"
        @keydown.up.prevent="move(-1)"
        @keydown.enter.prevent="selectActive"
        @keydown.esc="open = false"
      />
      <div v-if="open && query.trim()" class="absolute z-20 mt-1 max-h-64 w-full overflow-auto rounded border border-gray-200 bg-white shadow-lg dark:border-dark-600 dark:bg-dark-800">
        <p v-if="loading" class="p-2 text-sm" role="status">{{ t('admin.riskCenter.settings.searchLoading') }}</p>
        <p v-else-if="failed" class="p-2 text-sm text-red-600" role="alert">{{ t('admin.riskCenter.settings.searchError') }}</p>
        <p v-else-if="!results.length" class="p-2 text-sm" role="status">{{ t('admin.riskCenter.settings.searchEmpty') }}</p>
        <ul :id="listId" role="listbox" :aria-label="t(kind === 'user' ? 'admin.riskCenter.settings.searchUsers' : 'admin.riskCenter.settings.searchGroups')">
          <li v-for="(item, index) in results" :id="`${listId}-${item.id}`" :key="item.id" role="option" :aria-selected="index === activeIndex" class="cursor-pointer px-3 py-2 text-sm hover:bg-gray-100 dark:hover:bg-dark-700" @mousedown.prevent @click="add(item)">
            {{ item.label }}
          </li>
        </ul>
      </div>
    </div>
    <p v-if="modelValue.length >= limit" class="text-sm text-gray-500" role="status">{{ t('admin.riskCenter.settings.selectionLimit', { limit }) }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, useId, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import * as users from '@/api/admin/users'
import * as groups from '@/api/admin/groups'

type Item = { id: number; label: string }
const props = defineProps<{ kind: 'user' | 'group'; modelValue: number[] }>()
const emit = defineEmits<{ 'update:modelValue': [value: number[]] }>()
const { t } = useI18n()
const listId = useId()
const limit = computed(() => props.kind === 'user' ? 1000 : 500)
const query = ref('')
const open = ref(false)
const loading = ref(false)
const failed = ref(false)
const resolutionFailed = ref(false)
const resolutionLoading = ref(false)
const pending = new Set<number>()
const activeIndex = ref(-1)
const results = ref<Item[]>([])
const known = ref<Record<number, string>>({})
const missing = ref<number[]>([])
let groupItems: Item[] | null = null
let timer: ReturnType<typeof setTimeout> | undefined
let generation = 0
let mounted = true

function userItem(user: Awaited<ReturnType<typeof users.getById>>): Item {
  return { id: user.id, label: `${user.email} · ${user.username} · #${user.id} · ${user.status}` }
}
async function loadGroups() {
  if (!groupItems) {
    const data = await groups.getAllIncludingInactive()
    groupItems = data.map(group => ({ id: group.id, label: `${group.name} · ${group.platform} · #${group.id}` }))
    known.value = { ...known.value, ...Object.fromEntries(groupItems.map(item => [item.id, item.label])) }
  }
  return groupItems
}
function selectedLabel(id: number) {
  return known.value[id] || (missing.value.includes(id) ? `#${id} (${t('admin.riskCenter.settings.notFound')})` : `#${id}`)
}
watch(() => props.modelValue.slice(), async ids => {
  if (props.kind === 'group') {
    try {
      const items = await loadGroups()
      missing.value = ids.filter(id => !items.some(item => item.id === id))
    } catch {
      resolutionFailed.value = true
    }
    return
  }
  const unresolved = ids.filter(id => !known.value[id] && !missing.value.includes(id) && !pending.has(id))
  unresolved.forEach(id => pending.add(id))
  resolutionLoading.value = pending.size > 0
  for (let offset = 0; offset < unresolved.length; offset += 10) {
    if (!mounted) break
    await Promise.all(unresolved.slice(offset, offset + 10).map(async id => {
      try {
        const item = userItem(await users.getById(id))
        known.value = { ...known.value, [id]: item.label }
      } catch (error) {
        if ((error as { status?: number }).status === 404) missing.value = [...missing.value, id]
        else resolutionFailed.value = true
      } finally {
        pending.delete(id)
        resolutionLoading.value = pending.size > 0
      }
    }))
  }
}, { immediate: true })
watch(query, value => {
  clearTimeout(timer)
  const version = ++generation
  results.value = []
  activeIndex.value = -1
  failed.value = false
  loading.value = !!value.trim()
  if (!value.trim()) return
  timer = setTimeout(async () => {
    try {
      let items: Item[]
      if (props.kind === 'user') {
        items = (await users.list(1, 20, { search: value.trim() })).items.map(userItem)
        const text = value.trim().replace(/^#/, '')
        const id = Number(text)
        if (/^\d+$/.test(text) && Number.isSafeInteger(id) && id > 0 && !items.some(item => item.id === id)) {
          try {
            items.unshift(userItem(await users.getById(id)))
          } catch (error) {
            if ((error as { status?: number }).status !== 404) throw error
          }
        }
      } else {
        items = (await loadGroups()).filter(item => item.label.toLowerCase().includes(value.trim().toLowerCase()))
      }
      if (version !== generation) return
      results.value = items.filter(item => !props.modelValue.includes(item.id))
    } catch {
      if (version === generation) failed.value = true
    } finally {
      if (version === generation) loading.value = false
    }
  }, 300)
})
function add(item: Item) {
  if (props.modelValue.includes(item.id) || props.modelValue.length >= limit.value) return
  known.value = { ...known.value, [item.id]: item.label }
  emit('update:modelValue', [...props.modelValue, item.id])
  query.value = ''
}
function remove(id: number) {
  emit('update:modelValue', props.modelValue.filter(value => value !== id))
}
function move(delta: number) {
  open.value = true
  if (!results.value.length) return
  if (activeIndex.value < 0) activeIndex.value = delta > 0 ? 0 : results.value.length - 1
  else activeIndex.value = (activeIndex.value + delta + results.value.length) % results.value.length
}
function selectActive() {
  const item = results.value[activeIndex.value]
  if (open.value && item) add(item)
}
onBeforeUnmount(() => { mounted = false; clearTimeout(timer); generation++ })
</script>
