/**
 * 分组模型级独立倍率区间计算与格式化工具。
 * 与后端 service.ComputeGroupRateRange 口径完全一致：
 * 将分组默认倍率与所有已配置的模型独立倍率合并计算 min/max，
 * 未配置或全部值相等时显示单值（如 0.6x），否则显示区间（如 0.4x ~ 0.7x）。
 */

import { platformCategoryOf } from '@/constants/platformCatalog'

export interface GroupRateRange {
  min: number
  max: number
  hasRange: boolean
}

export interface GroupDisplayRateInput {
  platform?: string | null
  rate_multiplier: number
  image_rate_independent?: boolean
  image_rate_multiplier?: number | null
}

/**
 * 解析分组展示基准倍率与有效用户专属倍率，严格对齐后端结算优先级：
 * 模型独立倍率 > 分组图片独立倍率（图片类目开启 image_rate_independent）> 用户专属分组倍率 > 分组默认倍率。
 */
export function resolveGroupDisplayRates(
  group: GroupDisplayRateInput,
  userRateMultiplier?: number | null
): { baseRate: number; effectiveUserRate: number | null } {
  const useIndependentImageRate =
    Boolean(group.image_rate_independent) &&
    platformCategoryOf(group.platform || '') === 'image' &&
    typeof group.image_rate_multiplier === 'number' &&
    Number.isFinite(group.image_rate_multiplier)

  if (useIndependentImageRate) {
    return {
      baseRate: group.image_rate_multiplier as number,
      effectiveUserRate: null
    }
  }
  return {
    baseRate: group.rate_multiplier,
    effectiveUserRate: userRateMultiplier ?? null
  }
}

export function formatRateNumber(value: number): string {
  if (!Number.isFinite(value) || value < 0) return '0'
  return Number(value.toFixed(4)).toString()
}

export function computeGroupRateRange(
  defaultRate: number | undefined | null,
  modelRateMultipliers?: Record<string, number> | null
): GroupRateRange {
  const base = typeof defaultRate === 'number' && Number.isFinite(defaultRate) && defaultRate >= 0 ? defaultRate : 1
  let min = base
  let max = base
  let validOverrideCount = 0

  if (modelRateMultipliers && typeof modelRateMultipliers === 'object') {
    for (const raw of Object.values(modelRateMultipliers)) {
      if (typeof raw !== 'number' || !Number.isFinite(raw)) continue
      const rate = raw < 0 ? 0 : raw
      validOverrideCount++
      if (rate < min) min = rate
      if (rate > max) max = rate
    }
  }

  return {
    min,
    max,
    hasRange: validOverrideCount > 0 && Math.abs(max - min) > 1e-9
  }
}

export function formatGroupRateLabel(
  defaultRate: number | undefined | null,
  modelRateMultipliers?: Record<string, number> | null
): string {
  if (defaultRate === undefined || defaultRate === null) return ''
  const range = computeGroupRateRange(defaultRate, modelRateMultipliers)
  if (!range.hasRange) {
    return `${formatRateNumber(range.min)}x`
  }
  return `${formatRateNumber(range.min)}x ~ ${formatRateNumber(range.max)}x`
}

export function buildGroupRateTooltip(
  defaultRate: number | undefined | null,
  modelRateMultipliers?: Record<string, number> | null,
  defaultLabel = '默认倍率'
): string {
  if (!modelRateMultipliers || Object.keys(modelRateMultipliers).length === 0) {
    return ''
  }
  const base = typeof defaultRate === 'number' && Number.isFinite(defaultRate) ? defaultRate : 1
  const lines = [`${defaultLabel}: ${formatRateNumber(base)}x`]
  const entries = Object.entries(modelRateMultipliers).sort(([a], [b]) => a.localeCompare(b))
  for (const [model, rate] of entries) {
    if (typeof rate === 'number' && Number.isFinite(rate)) {
      lines.push(`${model}: ${formatRateNumber(rate)}x`)
    }
  }
  return lines.join('\n')
}
