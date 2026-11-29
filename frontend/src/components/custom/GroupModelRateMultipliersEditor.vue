<template>
  <div class="rounded-lg border border-gray-200 bg-gray-50/70 p-3 dark:border-dark-600 dark:bg-dark-800/60">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <div>
        <div class="text-xs font-semibold text-gray-800 dark:text-gray-200">
          {{ t('mediaAdmin.modelRates.title') }}
        </div>
        <p class="mt-0.5 text-xs text-gray-500 dark:text-gray-400">
          {{ t('mediaAdmin.modelRates.hintPrefix', { rate: defaultRateDisplay }) }}
          <span class="font-semibold text-primary-600 dark:text-primary-400">{{ rangePreview }}</span>
        </p>
      </div>
      <button
        type="button"
        class="inline-flex items-center gap-1 rounded-md border border-primary-300 bg-white px-2.5 py-1 text-xs font-medium text-primary-600 hover:bg-primary-50 dark:border-primary-700 dark:bg-dark-700 dark:text-primary-400 dark:hover:bg-dark-600"
        @click="addRow"
      >
        {{ t('mediaAdmin.modelRates.addButton') }}
      </button>
    </div>

    <!-- 快捷模板（Seedream 推荐模型） -->
    <div v-if="suggestedModels.length > 0" class="mt-2 flex flex-wrap items-center gap-1.5">
      <span class="text-[11px] text-gray-400">{{ t('mediaAdmin.modelRates.quickFill') }}</span>
      <button
        v-for="m in suggestedModels"
        :key="m"
        type="button"
        class="rounded border border-gray-200 bg-white px-1.5 py-0.5 text-[11px] text-gray-600 hover:border-primary-400 hover:text-primary-600 dark:border-dark-600 dark:bg-dark-700 dark:text-gray-300"
        @click="addSuggested(m)"
      >
        + {{ m }}
      </button>
    </div>

    <div v-if="rows.length > 0" class="mt-3 space-y-2">
      <div
        v-for="(row, idx) in rows"
        :key="idx"
        class="flex items-center gap-2"
      >
        <input
          v-model="row.model"
          type="text"
          class="input flex-1 text-xs"
          :placeholder="t('mediaAdmin.modelRates.modelPlaceholder')"
          @input="emitChange"
        />
        <div class="relative w-28">
          <input
            v-model="row.rate"
            type="number"
            step="0.01"
            min="0"
            max="1000"
            class="input pr-6 text-xs"
            placeholder="0.4"
            @input="emitChange"
          />
          <span class="pointer-events-none absolute right-2 top-1/2 -translate-y-1/2 text-xs text-gray-400">x</span>
        </div>
        <button
          type="button"
          class="rounded p-1 text-gray-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-900/20"
          :title="t('mediaAdmin.modelRates.remove')"
          @click="removeRow(idx)"
        >
          ✕
        </button>
      </div>
      <p v-if="validationError" class="text-xs text-red-600 dark:text-red-400">
        {{ validationError }}
      </p>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { formatGroupRateLabel, formatRateNumber } from '@/utils/customGroupRateDisplay'

interface Props {
  modelValue?: Record<string, number> | null
  defaultRate?: number
  platform?: string
}

const props = withDefaults(defineProps<Props>(), {
  modelValue: null,
  defaultRate: 1,
  platform: ''
})

const emit = defineEmits<{
  (e: 'update:modelValue', value: Record<string, number>): void
}>()

const { t } = useI18n()

interface RateRow {
  model: string
  rate: string
}

const rows = ref<RateRow[]>([])
let syncingFromInternal = false

function syncFromProp(val: Record<string, number> | null | undefined) {
  if (!val || typeof val !== 'object') {
    rows.value = []
    return
  }
  rows.value = Object.entries(val).map(([model, rate]) => ({
    model,
    rate: String(rate)
  }))
}

watch(
  () => props.modelValue,
  (val) => {
    if (syncingFromInternal) return
    syncFromProp(val)
  },
  { immediate: true, deep: true }
)

const suggestedModels = computed(() => {
  if (props.platform === 'seedream') {
    return [
      'doubao-seedream-5-5-261028',
      'doubao-seedream-5-0-flash-260915',
      'doubao-seedream-5-0-pro-260628'
    ]
  }
  return []
})

function computeValidationError(): string | null {
  const seenLower = new Set<string>()
  for (const row of rows.value) {
    const model = row.model.trim()
    const rawRate = String(row.rate ?? '').trim()
    if (!model && !rawRate) continue
    if (!model) {
      return t('mediaAdmin.modelRates.errors.emptyModel')
    }
    if (model.includes('*')) {
      return t('mediaAdmin.modelRates.errors.wildcardForbidden')
    }
    const lower = model.toLowerCase()
    if (seenLower.has(lower)) {
      return t('mediaAdmin.modelRates.errors.duplicateModel', { model })
    }
    seenLower.add(lower)
    const num = Number(rawRate)
    if (rawRate === '' || !Number.isFinite(num) || num < 0 || num > 1000) {
      return t('mediaAdmin.modelRates.errors.invalidRate', { model })
    }
  }
  return null
}

const validationError = computed(() => computeValidationError())

const currentMap = computed<Record<string, number>>(() => {
  const out: Record<string, number> = {}
  for (const row of rows.value) {
    const model = row.model.trim()
    const rawRate = String(row.rate ?? '').trim()
    const num = Number(rawRate)
    if (model && !model.includes('*') && rawRate !== '' && Number.isFinite(num) && num >= 0 && num <= 1000) {
      out[model] = num
    }
  }
  return out
})

const defaultRateDisplay = computed(() => `${formatRateNumber(props.defaultRate ?? 1)}x`)
const rangePreview = computed(() => formatGroupRateLabel(props.defaultRate ?? 1, currentMap.value))

function validate(): string | null {
  return computeValidationError()
}

defineExpose({ validate })

function emitChange() {
  syncingFromInternal = true
  emit('update:modelValue', { ...currentMap.value })
  queueMicrotask(() => {
    syncingFromInternal = false
  })
}

function addRow() {
  rows.value.push({ model: '', rate: String(props.defaultRate ?? 1) })
}

function addSuggested(model: string) {
  if (rows.value.some((r) => r.model.trim().toLowerCase() === model.toLowerCase())) {
    return
  }
  rows.value.push({ model, rate: String(props.defaultRate ?? 1) })
  emitChange()
}

function removeRow(idx: number) {
  rows.value.splice(idx, 1)
  emitChange()
}
</script>
