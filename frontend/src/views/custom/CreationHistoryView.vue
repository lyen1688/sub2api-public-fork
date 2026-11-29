<template>
  <AppLayout>
    <div class="space-y-4">
      <!-- 顶部标题与临时链接有效期说明 -->
      <div class="flex flex-col justify-between gap-3 sm:flex-row sm:items-center">
        <div>
          <h1 class="text-xl font-semibold text-gray-900 dark:text-white">{{ t('mediaCreations.title') }}</h1>
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
            {{ t('mediaCreations.description') }}
          </p>
        </div>
        <button
          type="button"
          class="btn btn-secondary inline-flex items-center gap-1.5 self-start sm:self-auto"
          :disabled="loading"
          @click="loadRecords()"
        >
          <Icon name="refresh" size="sm" :class="loading ? 'animate-spin' : ''" />
          <span>{{ t('mediaCreations.refresh') }}</span>
        </button>
      </div>

      <!-- 临时链接有效期提示横幅 -->
      <div class="rounded-xl border border-amber-200 bg-amber-50/80 px-4 py-3 text-xs text-amber-800 dark:border-amber-800/60 dark:bg-amber-900/20 dark:text-amber-200">
        <span class="font-semibold">{{ t('mediaCreations.expiryNoticeTitle') }}</span>
        {{ t('mediaCreations.expiryNoticeBody', { days: retentionDays }) }}
      </div>

      <!-- 筛选栏 -->
      <div class="card p-4">
        <div class="flex flex-wrap items-center gap-3">
          <!-- 媒体类目切换（含视频预留） -->
          <div class="inline-flex rounded-lg bg-gray-100 p-1 dark:bg-dark-700">
            <button
              v-for="tab in mediaTypeTabs"
              :key="tab.value"
              type="button"
              class="rounded-md px-3 py-1.5 text-xs font-medium transition-colors"
              :class="filters.media_type === tab.value
                ? 'bg-white text-primary-600 shadow-sm dark:bg-dark-600 dark:text-primary-400'
                : 'text-gray-600 hover:text-gray-900 dark:text-gray-400 dark:hover:text-gray-200'"
              @click="selectMediaType(tab.value)"
            >
              {{ tab.label }}
              <span v-if="tab.badge" class="ml-1 rounded bg-gray-200 px-1 py-0.5 text-[10px] text-gray-500 dark:bg-dark-500 dark:text-gray-300">
                {{ tab.badge }}
              </span>
            </button>
          </div>

          <select v-model="filters.mode" class="input w-32 text-xs" @change="resetAndLoad">
            <option value="">{{ t('mediaCreations.modes.all') }}</option>
            <option value="sync">{{ t('mediaCreations.modes.sync') }}</option>
            <option value="async">{{ t('mediaCreations.modes.async') }}</option>
          </select>

          <select v-model="filters.status" class="input w-36 text-xs" @change="resetAndLoad">
            <option value="">{{ t('mediaCreations.status.all') }}</option>
            <option value="queued">{{ t('mediaCreations.status.queued') }}</option>
            <option value="processing">{{ t('mediaCreations.status.processing') }}</option>
            <option value="succeeded">{{ t('mediaCreations.status.succeeded') }}</option>
            <option value="failed">{{ t('mediaCreations.status.failed') }}</option>
            <option value="indeterminate">{{ t('mediaCreations.status.indeterminate') }}</option>
          </select>

          <input
            v-model="filters.model"
            type="text"
            class="input w-56 text-xs"
            :placeholder="t('mediaCreations.modelPlaceholder')"
            @keyup.enter="resetAndLoad"
          />

          <button type="button" class="btn btn-primary btn-sm" @click="resetAndLoad">
            {{ t('mediaCreations.search') }}
          </button>
        </div>
      </div>

      <!-- 视频预留空态说明 -->
      <div
        v-if="filters.media_type === 'video' && items.length === 0 && !loading"
        class="card p-10 text-center"
      >
        <div class="text-base font-medium text-gray-800 dark:text-gray-200">{{ t('mediaCreations.videoReservedTitle') }}</div>
        <p class="mt-2 text-xs text-gray-500 dark:text-gray-400">
          {{ t('mediaCreations.videoReservedDesc') }}
        </p>
      </div>

      <!-- 加载态 -->
      <div v-else-if="loading && items.length === 0" class="card p-12 text-center text-sm text-gray-500">
        {{ t('mediaCreations.loading') }}
      </div>

      <!-- 空态 -->
      <div v-else-if="items.length === 0" class="card p-12 text-center">
        <div class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('mediaCreations.emptyTitle') }}</div>
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
          {{ t('mediaCreations.emptyDesc') }}
        </p>
      </div>

      <!-- 作品卡片网格 -->
      <div v-else class="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
        <div
          v-for="record in items"
          :key="record.id"
          class="card flex flex-col overflow-hidden transition-shadow hover:shadow-md"
        >
          <!-- 预览区域 -->
          <div
            class="relative flex aspect-[16/10] items-center justify-center bg-gray-100 dark:bg-dark-800"
            :class="{ 'creation-checkerboard': isTransparentAsset(displayCoverAsset(record)) }"
          >
            <!-- 进行中进度态 -->
            <div
              v-if="record.status === 'processing' || record.status === 'queued'"
              class="flex w-full flex-col items-center justify-center px-6 text-center"
            >
              <div class="h-8 w-8 animate-spin rounded-full border-2 border-primary-500 border-t-transparent" />
              <div class="mt-3 text-xs font-medium text-gray-700 dark:text-gray-200">
                {{ t('mediaCreations.asyncGenerating', { progress: record.progress || 10 }) }}
              </div>
              <div class="mt-2 h-1.5 w-40 overflow-hidden rounded-full bg-gray-200 dark:bg-dark-600">
                <div
                  class="h-full rounded-full bg-primary-500 transition-all"
                  :style="{ width: `${Math.max(10, Math.min(100, record.progress || 10))}%` }"
                />
              </div>
            </div>

            <!-- 失败态 -->
            <div v-else-if="record.status === 'failed' || record.status === 'indeterminate'" class="px-5 text-center">
              <div class="text-xs font-semibold text-red-600 dark:text-red-400">
                {{ statusLabel(record.status) }}
              </div>
              <p class="mt-1 line-clamp-3 text-[11px] text-gray-500 dark:text-gray-400">
                {{ record.error_message || t('mediaCreations.defaultTaskError') }}
              </p>
            </div>

            <!-- 作品预览（区分 Base64 内联省略与临时链接过期/裂图，支持视频预留） -->
            <template v-else-if="primaryAsset(record)">
              <div
                v-if="record.assets?.every((a) => a.source === 'inline_omitted')"
                class="flex flex-col items-center justify-center px-5 text-center text-gray-400"
              >
                <span class="text-xs font-medium text-gray-500 dark:text-gray-300">{{ t('mediaCreations.inlineOmitted') }}</span>
              </div>
              <div
                v-else-if="firstPreviewableIndex(record) < 0"
                class="flex flex-col items-center justify-center px-5 text-center text-gray-400"
              >
                <span class="text-xs font-medium text-gray-500 dark:text-gray-300">{{ t('mediaCreations.expiredTitle') }}</span>
                <span class="mt-1 text-[11px]">{{ t('mediaCreations.expiredHint') }}</span>
              </div>
              <video
                v-else-if="record.media_type === 'video' && safeMediaUrl(displayCoverAsset(record)?.url)"
                :src="safeMediaUrl(displayCoverAsset(record)?.url)"
                controls
                class="h-full w-full object-contain"
              />
               <img
                v-else-if="safeMediaUrl(displayCoverAsset(record)?.url)"
                :src="safeMediaUrl(displayCoverAsset(record)?.url)"
                :alt="record.prompt_summary || record.requested_model"
                referrerpolicy="no-referrer"
                loading="lazy"
                class="h-full w-full cursor-pointer"
                :class="isTransparentAsset(displayCoverAsset(record)) ? 'object-contain p-2' : 'object-cover'"
                @click="openPreview(record, firstPreviewableIndex(record))"
                @error="markAssetBroken(record.id, firstPreviewableIndex(record))"
              />
              <div v-else class="px-5 text-center text-xs text-gray-400">
                {{ t('mediaCreations.inlineOmitted') }}
              </div>
            </template>

            <!-- 角标：模式 + 状态 + 多图数量 -->
            <div class="absolute left-2.5 top-2.5 flex items-center gap-1.5">
              <span class="rounded-md bg-black/60 px-2 py-0.5 text-[10px] font-medium text-white">
                {{ record.mode === 'async' ? t('mediaCreations.modes.asyncShort') : t('mediaCreations.modes.syncShort') }}
              </span>
              <span
                class="rounded-md px-2 py-0.5 text-[10px] font-medium"
                :class="statusBadgeClass(record.status)"
              >
                {{ statusLabel(record.status) }}
              </span>
            </div>
            <span
              v-if="record.assets && record.assets.length > 1"
              class="absolute bottom-2.5 right-2.5 rounded-md bg-black/65 px-2 py-0.5 text-[10px] font-medium text-white"
            >
              {{ t('mediaCreations.totalImages', { count: record.assets.length }) }}
            </span>
          </div>

          <!-- 信息主体 -->
          <div class="flex flex-1 flex-col justify-between p-3.5 text-xs">
            <div class="space-y-1.5">
              <div class="flex items-center justify-between gap-2">
                <span class="truncate font-semibold text-gray-900 dark:text-white" :title="record.upstream_model || record.requested_model">
                  {{ record.upstream_model || record.requested_model }}
                </span>
                <span class="shrink-0 rounded bg-gray-100 px-1.5 py-0.5 text-[10px] text-gray-600 dark:bg-dark-700 dark:text-gray-300">
                  {{ record.platform }}
                </span>
              </div>

              <p
                v-if="record.prompt_summary"
                class="line-clamp-2 text-gray-600 dark:text-gray-400"
                :title="record.prompt_summary"
              >
                {{ record.prompt_summary }}
              </p>

              <div class="flex flex-wrap items-center gap-x-3 gap-y-1 pt-1 text-[11px] text-gray-500 dark:text-gray-400">
                <span v-if="record.size">{{ t('mediaCreations.meta.size', { size: record.size }) }}</span>
                <span v-if="record.input_image_count > 0">{{ t('mediaCreations.meta.inputImages', { count: record.input_image_count }) }}</span>
                <span v-if="record.output_count > 0">{{ t('mediaCreations.meta.outputImages', { count: record.output_count }) }}</span>
                <span v-if="record.rate_multiplier != null">{{ t('mediaCreations.meta.rate', { rate: record.rate_multiplier }) }}</span>
                <span v-if="record.duration_ms">{{ t('mediaCreations.meta.duration', { sec: (record.duration_ms / 1000).toFixed(1) }) }}</span>
              </div>

              <div class="flex items-center justify-between text-[11px] text-gray-400">
                <span>{{ formatDateTime(record.created_at) }}</span>
                <span v-if="primaryAsset(record)?.expires_at" :class="isAssetExpired(primaryAsset(record)!) ? 'text-red-500' : 'text-amber-600 dark:text-amber-400'">
                  {{ expiryHint(primaryAsset(record)!) }}
                </span>
              </div>
            </div>

            <!-- 底部操作栏 -->
            <div class="mt-3 flex items-center justify-between border-t border-gray-100 pt-2.5 dark:border-dark-700">
              <div class="flex items-center gap-2">
                <button
                  v-if="hasPreviewableAsset(record)"
                  type="button"
                  class="text-xs font-medium text-primary-600 hover:underline dark:text-primary-400"
                  @click="openPreview(record, Math.max(0, firstPreviewableIndex(record)))"
                >
                  {{ t('mediaCreations.actions.view') }}
                </button>
                <button
                  v-if="displayCoverAsset(record) && safeMediaUrl(displayCoverAsset(record)?.url) && !isAssetExpired(displayCoverAsset(record)!)"
                  type="button"
                  class="text-xs text-gray-600 hover:text-gray-900 dark:text-gray-400 dark:hover:text-white"
                  @click="copyURL(safeMediaUrl(displayCoverAsset(record)!.url))"
                >
                  {{ t('mediaCreations.actions.copyUrl') }}
                </button>
                <a
                  v-if="displayCoverAsset(record) && safeMediaUrl(displayCoverAsset(record)?.url) && !isAssetExpired(displayCoverAsset(record)!)"
                  :href="safeMediaUrl(displayCoverAsset(record)!.url)"
                  target="_blank"
                  rel="noopener noreferrer"
                  download
                  class="text-xs text-gray-600 hover:text-gray-900 dark:text-gray-400 dark:hover:text-white"
                >
                  {{ t('mediaCreations.actions.download') }}
                </a>
              </div>
              <button
                type="button"
                class="text-xs text-gray-400 hover:text-red-500 disabled:opacity-50"
                :disabled="Boolean(deletingMap[record.id])"
                @click="handleDelete(record)"
              >
                {{ t('mediaCreations.actions.delete') }}
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- 分页 -->
      <Pagination
        v-if="pagination.total > 0"
        :page="pagination.page"
        :total="pagination.total"
        :page-size="pagination.page_size"
        @update:page="handlePageChange"
        @update:pageSize="handlePageSizeChange"
      />
    </div>

    <!-- 大图预览弹窗 -->
    <BaseDialog
      :show="Boolean(previewRecord)"
      :title="previewRecord ? `${previewRecord.upstream_model || previewRecord.requested_model} · ${t('mediaCreations.preview.titleSuffix')}` : ''"
      width="extra-wide"
      @close="previewRecord = null"
    >
      <div v-if="previewRecord" class="space-y-4">
        <div
          class="flex min-h-[320px] items-center justify-center rounded-lg p-4"
          :class="isTransparentAsset(currentPreviewAsset) ? 'creation-checkerboard-dark' : 'bg-gray-950/90'"
        >
          <video
            v-if="previewRecord.media_type === 'video' && safeMediaUrl(currentPreviewAsset?.url) && !isAssetBroken(previewRecord.id, previewIndex)"
            :src="safeMediaUrl(currentPreviewAsset?.url)"
            controls
            class="max-h-[65vh] max-w-full rounded object-contain"
          />
          <img
            v-else-if="safeMediaUrl(currentPreviewAsset?.url) && !isAssetExpired(currentPreviewAsset!) && !isAssetBroken(previewRecord.id, previewIndex)"
            :src="safeMediaUrl(currentPreviewAsset?.url)"
            referrerpolicy="no-referrer"
            class="max-h-[65vh] max-w-full rounded object-contain"
            @error="markAssetBroken(previewRecord.id, previewIndex)"
          />
          <div v-else class="text-sm text-gray-400">{{ t('mediaCreations.preview.unavailable') }}</div>
        </div>

        <div v-if="previewRecord.assets.length > 1" class="flex flex-wrap items-center justify-center gap-2">
          <button
            v-for="(asset, idx) in previewRecord.assets"
            :key="idx"
            type="button"
            class="rounded-md border px-3 py-1 text-xs"
            :class="previewIndex === idx
              ? 'border-primary-500 bg-primary-50 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300'
              : 'border-gray-200 text-gray-600 dark:border-dark-600 dark:text-gray-400'"
            @click="previewIndex = idx"
          >
            {{ formatAssetTabLabel(asset, idx) }}
          </button>
        </div>

        <div class="rounded-lg bg-gray-50 p-3 text-xs text-gray-600 dark:bg-dark-800 dark:text-gray-300">
          <div v-if="previewRecord.prompt_summary" class="mb-2">
            <span class="font-semibold">{{ t('mediaCreations.preview.promptLabel') }}</span>{{ previewRecord.prompt_summary }}
          </div>
          <div class="flex flex-wrap items-center justify-between gap-2 text-[11px] text-gray-500">
            <div class="flex items-center gap-3">
              <span>{{ t('mediaCreations.preview.sourceLabel') }}{{ currentPreviewAsset?.source === 'r2' ? t('mediaCreations.preview.sourceR2') : t('mediaCreations.preview.sourceUpstream') }}</span>
              <button
                v-if="currentPreviewAsset && safeMediaUrl(currentPreviewAsset.url) && !isAssetExpired(currentPreviewAsset)"
                type="button"
                class="font-medium text-primary-600 hover:underline dark:text-primary-400"
                @click="copyURL(safeMediaUrl(currentPreviewAsset.url))"
              >
                {{ t('mediaCreations.actions.copyUrl') }}
              </button>
              <a
                v-if="currentPreviewAsset && safeMediaUrl(currentPreviewAsset.url) && !isAssetExpired(currentPreviewAsset)"
                :href="safeMediaUrl(currentPreviewAsset.url)"
                target="_blank"
                rel="noopener noreferrer"
                download
                class="font-medium text-primary-600 hover:underline dark:text-primary-400"
              >
                {{ t('mediaCreations.actions.download') }}
              </a>
            </div>
            <span v-if="currentPreviewAsset?.expires_at">{{ expiryHint(currentPreviewAsset) }}</span>
          </div>
        </div>
      </div>
    </BaseDialog>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Pagination from '@/components/common/Pagination.vue'
import Icon from '@/components/icons/Icon.vue'
import { useAppStore } from '@/stores/app'
import {
  deleteCreation,
  listCreations,
  type MediaCreationAsset,
  type MediaCreationRecord,
  type MediaCreationStatus
} from '@/api/customCreations'

const { t } = useI18n()
const appStore = useAppStore()

const mediaTypeTabs = computed(() => [
  { value: '', label: t('mediaCreations.tabs.all') },
  { value: 'image', label: t('mediaCreations.tabs.image') },
  { value: 'video', label: t('mediaCreations.tabs.video'), badge: t('mediaCreations.tabs.reserved') }
])

const loading = ref(false)
const items = ref<MediaCreationRecord[]>([])
const retentionDays = ref(30)
const brokenMap = reactive<Record<string, boolean>>({})
const deletingMap = reactive<Record<number, boolean>>({})

const filters = reactive({
  media_type: '',
  mode: '',
  status: '',
  model: ''
})

const pagination = reactive({
  page: 1,
  page_size: 18,
  total: 0
})

const previewRecord = ref<MediaCreationRecord | null>(null)
const previewIndex = ref(0)
const currentPreviewAsset = computed<MediaCreationAsset | null>(() => {
  if (!previewRecord.value || !previewRecord.value.assets?.length) return null
  return previewRecord.value.assets[previewIndex.value] ?? previewRecord.value.assets[0] ?? null
})

const nowTs = ref(Date.now())
let pollTimer: ReturnType<typeof setInterval> | null = null
let clockTimer: ReturnType<typeof setInterval> | null = null
let unmounted = false
let loadSeq = 0
let activeVisibleLoads = 0

function syncNowClock() {
  if (unmounted) return
  if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return
  nowTs.value = Date.now()
}

function safeMediaUrl(raw?: string | null): string {
  const trimmed = (raw || '').trim()
  if (!trimmed) return ''
  return /^https?:\/\//i.test(trimmed) ? trimmed : ''
}

function brokenKey(recordId: number, idx: number): string {
  return `${recordId}:${idx}`
}

function isAssetBroken(recordId: number, idx: number): boolean {
  return Boolean(brokenMap[brokenKey(recordId, idx)])
}

function markAssetBroken(recordId: number, idx: number) {
  if (idx < 0) return
  brokenMap[brokenKey(recordId, idx)] = true
}

function clearBrokenAssets() {
  for (const k of Object.keys(brokenMap)) {
    delete brokenMap[k]
  }
}

function updatePolling() {
  if (unmounted) {
    if (pollTimer) {
      clearInterval(pollTimer)
      pollTimer = null
    }
    return
  }
  const hasActive = items.value.some((r) => r.status === 'processing' || r.status === 'queued')
  if (hasActive && !pollTimer) {
    pollTimer = setInterval(() => {
      if (
        unmounted ||
        activeVisibleLoads > 0 ||
        (typeof document !== 'undefined' && document.visibilityState === 'hidden')
      ) {
        return
      }
      void loadRecords(true)
    }, 5000)
  } else if (!hasActive && pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

async function loadRecords(silent = false) {
  const seq = ++loadSeq
  if (!silent) {
    clearBrokenAssets()
    activeVisibleLoads++
    loading.value = true
  }
  try {
    const res = await listCreations({
      page: pagination.page,
      page_size: pagination.page_size,
      media_type: filters.media_type || undefined,
      mode: filters.mode || undefined,
      status: filters.status || undefined,
      model: filters.model.trim() || undefined
    })
    if (unmounted || seq !== loadSeq) return
    items.value = res.items || []
    pagination.total = res.total || 0
    if (res.retention_days > 0) {
      retentionDays.value = res.retention_days
    }
    updatePolling()
  } catch (err) {
    if (!silent && !unmounted && seq === loadSeq) {
      appStore.showError(err instanceof Error ? err.message : t('mediaCreations.toast.loadFailed'))
    }
  } finally {
    if (!silent) {
      activeVisibleLoads = Math.max(0, activeVisibleLoads - 1)
      if (!unmounted && activeVisibleLoads === 0) {
        loading.value = false
      }
    }
  }
}

function selectMediaType(val: string) {
  filters.media_type = val
  resetAndLoad()
}

function resetAndLoad() {
  pagination.page = 1
  void loadRecords()
}

function handlePageChange(p: number) {
  pagination.page = p
  void loadRecords()
}

function handlePageSizeChange(size: number) {
  pagination.page_size = size
  pagination.page = 1
  void loadRecords()
}

function isTransparentAsset(asset?: MediaCreationAsset | null): boolean {
  if (!asset) return false
  if (asset.background?.toLowerCase() === 'transparent') return true
  return typeof asset.z_index === 'number' && asset.z_index > 0
}

function formatAssetTabLabel(asset: MediaCreationAsset, idx: number): string {
  let label = t('mediaCreations.preview.itemIndex', { index: idx + 1 })
  if (typeof asset.z_index === 'number') {
    label = asset.z_index === 0
      ? t('mediaCreations.preview.baseLayer')
      : t('mediaCreations.preview.layerItem', { z: asset.z_index })
    if (asset.name) {
      label += ` · ${asset.name}`
    }
  }
  return asset.size ? `${label} (${asset.size})` : label
}

function primaryAsset(record: MediaCreationRecord): MediaCreationAsset | null {
  return record.assets && record.assets.length > 0 ? record.assets[0] : null
}

function firstPreviewableIndex(record: MediaCreationRecord): number {
  if (!record.assets || record.assets.length === 0) return -1
  for (let i = 0; i < record.assets.length; i++) {
    const asset = record.assets[i]
    if (safeMediaUrl(asset?.url) && !isAssetExpired(asset) && !isAssetBroken(record.id, i)) {
      return i
    }
  }
  return -1
}

function displayCoverAsset(record: MediaCreationRecord): MediaCreationAsset | null {
  const idx = firstPreviewableIndex(record)
  if (idx >= 0 && record.assets) {
    return record.assets[idx] ?? null
  }
  return primaryAsset(record)
}

function hasPreviewableAsset(record: MediaCreationRecord): boolean {
  return firstPreviewableIndex(record) >= 0
}

function isAssetExpired(asset: MediaCreationAsset): boolean {
  if (!asset.expires_at) return false
  const ts = Date.parse(asset.expires_at)
  return Number.isFinite(ts) && ts <= nowTs.value
}

function expiryHint(asset: MediaCreationAsset): string {
  if (!asset.expires_at) return t('mediaCreations.expiry.saveSoon')
  const ts = Date.parse(asset.expires_at)
  if (!Number.isFinite(ts)) return t('mediaCreations.expiry.saveSoon')
  const diffMs = ts - nowTs.value
  if (diffMs <= 0) return t('mediaCreations.expiry.expired')
  const hours = Math.floor(diffMs / 3600000)
  const mins = Math.floor((diffMs % 3600000) / 60000)
  if (hours >= 1) return t('mediaCreations.expiry.inHours', { hours })
  return t('mediaCreations.expiry.inMinutes', { mins: Math.max(1, mins) })
}

function statusLabel(status: MediaCreationStatus): string {
  switch (status) {
    case 'queued':
      return t('mediaCreations.status.queued')
    case 'processing':
      return t('mediaCreations.status.processing')
    case 'succeeded':
      return t('mediaCreations.status.succeeded')
    case 'failed':
      return t('mediaCreations.status.failed')
    case 'indeterminate':
      return t('mediaCreations.status.indeterminate')
    default:
      return status
  }
}

function statusBadgeClass(status: MediaCreationStatus): string {
  switch (status) {
    case 'succeeded':
      return 'bg-emerald-500/90 text-white'
    case 'processing':
    case 'queued':
      return 'bg-blue-500/90 text-white'
    case 'failed':
      return 'bg-red-500/90 text-white'
    default:
      return 'bg-amber-500/90 text-white'
  }
}

function formatDateTime(iso: string): string {
  if (!iso) return '-'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString()
}

function openPreview(record: MediaCreationRecord, index: number) {
  previewRecord.value = record
  previewIndex.value = index >= 0 ? index : 0
}

async function copyURL(url: string) {
  try {
    await navigator.clipboard.writeText(url)
    appStore.showSuccess(t('mediaCreations.toast.copied'))
  } catch {
    appStore.showError(t('mediaCreations.toast.copyFailed'))
  }
}

async function handleDelete(record: MediaCreationRecord) {
  if (deletingMap[record.id]) return
  deletingMap[record.id] = true
  try {
    await deleteCreation(record.id)
    appStore.showSuccess(t('mediaCreations.toast.deleted'))
    if (items.value.length === 1 && pagination.page > 1) {
      pagination.page--
    }
    await loadRecords()
  } catch (err) {
    appStore.showError(err instanceof Error ? err.message : t('mediaCreations.toast.deleteFailed'))
  } finally {
    delete deletingMap[record.id]
  }
}

onMounted(() => {
  nowTs.value = Date.now()
  clockTimer = setInterval(syncNowClock, 15000)
  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', syncNowClock)
  }
  void loadRecords()
})

onUnmounted(() => {
  unmounted = true
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
  if (clockTimer) {
    clearInterval(clockTimer)
    clockTimer = null
  }
  if (typeof document !== 'undefined') {
    document.removeEventListener('visibilitychange', syncNowClock)
  }
})
</script>

<style scoped>
.creation-checkerboard {
  background-color: #f3f4f6;
  background-image:
    linear-gradient(45deg, #e5e7eb 25%, transparent 25%),
    linear-gradient(-45deg, #e5e7eb 25%, transparent 25%),
    linear-gradient(45deg, transparent 75%, #e5e7eb 75%),
    linear-gradient(-45deg, transparent 75%, #e5e7eb 75%);
  background-size: 16px 16px;
  background-position: 0 0, 0 8px, 8px -8px, -8px 0;
}

.dark .creation-checkerboard,
.creation-checkerboard-dark {
  background-color: #1f242d;
  background-image:
    linear-gradient(45deg, #2b313d 25%, transparent 25%),
    linear-gradient(-45deg, #2b313d 25%, transparent 25%),
    linear-gradient(45deg, transparent 75%, #2b313d 75%),
    linear-gradient(-45deg, transparent 75%, #2b313d 75%);
  background-size: 18px 18px;
  background-position: 0 0, 0 9px, 9px -9px, -9px 0;
}
</style>
