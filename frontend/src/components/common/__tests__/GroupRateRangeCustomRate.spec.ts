import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import GroupBadge from '../GroupBadge.vue'
import GroupOptionItem from '../GroupOptionItem.vue'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({
    t: (key: string) => key
  })
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    cachedPublicSettings: null
  })
}))

describe('GroupBadge & GroupOptionItem user custom rate with model overrides', () => {
  it('uses userRateMultiplier as fallback base rate when computing model rate range', () => {
    setActivePinia(createPinia())
    const props = {
      name: 'Seedream 图像组',
      platform: 'seedream' as const,
      rateMultiplier: 0.6,
      userRateMultiplier: 0.2,
      modelRateMultipliers: {
        'doubao-seedream-5-5-261028': 0.4
      }
    }

    const badge = mount(GroupBadge, { props })
    expect(badge.text()).toContain('0.2x ~ 0.4x')
    expect(badge.text()).not.toContain('0.6x')

    const option = mount(GroupOptionItem, { props })
    expect(option.text()).toContain('0.2x ~ 0.4x')
    expect(option.text()).not.toContain('0.6x')
  })

  it('keeps crossed-out default rate when model override equals user custom rate', () => {
    setActivePinia(createPinia())
    const props = {
      name: 'Seedream 图像组',
      platform: 'seedream' as const,
      rateMultiplier: 0.6,
      userRateMultiplier: 0.2,
      modelRateMultipliers: {
        'doubao-seedream-5-5-261028': 0.2
      }
    }

    const badge = mount(GroupBadge, { props })
    expect(badge.text()).toContain('0.6x')
    expect(badge.text()).toContain('0.2x')
    expect(badge.text()).not.toContain('~')
  })
})
