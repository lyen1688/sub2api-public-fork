import { describe, expect, it } from 'vitest'
import {
  buildGroupRateTooltip,
  computeGroupRateRange,
  formatGroupRateLabel
} from '../customGroupRateDisplay'

describe('customGroupRateDisplay', () => {
  it('无模型独立倍率时保持单值展示', () => {
    expect(formatGroupRateLabel(0.6, null)).toBe('0.6x')
    expect(formatGroupRateLabel(1, {})).toBe('1x')
    expect(computeGroupRateRange(0.6, null)).toEqual({ min: 0.6, max: 0.6, hasRange: false })
  })

  it('同时存在低于和高于默认倍率的模型时显示 min ~ max 区间', () => {
    const overrides = {
      'doubao-seedream-5-5-261028': 0.4,
      'doubao-seedream-5-0-pro': 0.7
    }
    expect(formatGroupRateLabel(0.6, overrides)).toBe('0.4x ~ 0.7x')
    expect(computeGroupRateRange(0.6, overrides)).toEqual({ min: 0.4, max: 0.7, hasRange: true })
  })

  it('将分组默认倍率纳入区间计算并生成悬浮明细', () => {
    const overrides = { 'doubao-seedream-5-5-261028': 0.4 }
    expect(formatGroupRateLabel(0.6, overrides)).toBe('0.4x ~ 0.6x')
    const tip = buildGroupRateTooltip(0.6, overrides, '默认倍率')
    expect(tip).toContain('默认倍率: 0.6x')
    expect(tip).toContain('doubao-seedream-5-5-261028: 0.4x')
  })

  it('全部独立倍率与默认倍率相等时折叠为单值', () => {
    expect(formatGroupRateLabel(0.6, { m1: 0.6 })).toBe('0.6x')
  })

  it('开启图片独立倍率时忽略用户分组专属倍率，遵循模型独立倍率 > 图片独立倍率 > 用户倍率优先级', async () => {
    const { resolveGroupDisplayRates } = await import('../customGroupRateDisplay')
    const seedreamGroup = {
      platform: 'seedream',
      rate_multiplier: 1.0,
      image_rate_independent: true,
      image_rate_multiplier: 0.8
    }
    const resolved = resolveGroupDisplayRates(seedreamGroup, 0.2)
    expect(resolved).toEqual({ baseRate: 0.8, effectiveUserRate: null })
    expect(
      formatGroupRateLabel(resolved.baseRate, { 'doubao-seedream-5-5-261028': 0.4 })
    ).toBe('0.4x ~ 0.8x')

    const nonIndependent = resolveGroupDisplayRates({ ...seedreamGroup, image_rate_independent: false }, 0.2)
    expect(nonIndependent).toEqual({ baseRate: 1.0, effectiveUserRate: 0.2 })
  })
})
