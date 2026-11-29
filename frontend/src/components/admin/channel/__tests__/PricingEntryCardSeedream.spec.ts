import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import PricingEntryCard from '../PricingEntryCard.vue'
import { createDefaultTimePricingForm, type PricingFormEntry } from '../types'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({
    t: (key: string) => key
  })
}))

vi.mock('@/api/admin/channels', () => ({
  default: {
    getModelDefaultPricing: vi.fn()
  }
}))

describe('PricingEntryCard Seedream manual tier addition', () => {
  it('adds matchable independent tier labels with official pixel intervals for Seedream', async () => {
    const entry: PricingFormEntry = {
      models: ['doubao-seedream-5-5-261028'],
      billing_mode: 'image',
      input_price: null,
      output_price: null,
      cache_write_price: null,
      cache_write_1h_price: null,
      cache_write_12h_price: null,
      cache_read_price: null,
      image_input_price: null,
      image_output_price: null,
      per_request_price: '0.23',
      per_input_image_price: '0.05',
      free_input_image_count: 0,
      intervals: [],
      time_pricing: createDefaultTimePricingForm(),
    }

    const wrapper = mount(PricingEntryCard, {
      props: { entry, platform: 'seedream' },
      global: { stubs: { Select: true, Icon: true, ModelTagInput: true, TimePricingSection: true, ChannelMinRateSection: true } }
    })

    const addBtn = wrapper.findAll('button').find(b => b.text().includes('admin.channels.form.addTier'))
    expect(addBtn).toBeDefined()
    await addBtn!.trigger('click')

    const emitted = wrapper.emitted('update')
    expect(emitted).toBeTruthy()
    const updated = emitted![0][0] as PricingFormEntry
    expect(updated.intervals).toHaveLength(1)
    expect(updated.intervals[0].tier_label).toBe('1K')
    expect(updated.intervals[0].min_tokens).toBe(0)
    expect(updated.intervals[0].max_tokens).toBe(1400000)

    const presetBtn = wrapper.findAll('button').find(b => b.text().includes('mediaAdmin.pricing.applySeedreamPreset'))
    expect(presetBtn).toBeDefined()
    await presetBtn!.trigger('click')
    const presetUpdated = emitted![1][0] as PricingFormEntry
    expect(presetUpdated.intervals).toHaveLength(4)
    expect(presetUpdated.intervals.map(iv => iv.tier_label)).toEqual(['1K', '1.5K', '2K', '3K'])
    expect(presetUpdated.intervals[0]).toMatchObject({ tier_label: '1K', min_tokens: 0, max_tokens: 1400000, per_request_price: '0.13' })
    expect(presetUpdated.intervals[1]).toMatchObject({ tier_label: '1.5K', min_tokens: 1400000, max_tokens: 2610000, per_request_price: '0.18' })
    expect(presetUpdated.intervals[2]).toMatchObject({ tier_label: '2K', min_tokens: 2610000, max_tokens: 4630000, per_request_price: '0.23' })
    expect(presetUpdated.intervals[3]).toMatchObject({ tier_label: '3K', min_tokens: 4630000, max_tokens: null, per_request_price: '0.52' })
  })

  it('keeps legacy 3-tier default labels (1K/2K/4K) for non-Seedream image platforms', async () => {
    let entry: PricingFormEntry = {
      models: ['gpt-image-1'],
      billing_mode: 'image',
      input_price: null,
      output_price: null,
      cache_write_price: null,
      cache_write_1h_price: null,
      cache_write_12h_price: null,
      cache_read_price: null,
      image_input_price: null,
      image_output_price: null,
      per_request_price: '0.04',
      per_input_image_price: null,
      free_input_image_count: null,
      intervals: [],
      time_pricing: createDefaultTimePricingForm(),
    }

    const wrapper = mount(PricingEntryCard, {
      props: { entry, platform: 'openai' },
      global: { stubs: { Select: true, Icon: true, ModelTagInput: true, TimePricingSection: true, ChannelMinRateSection: true } }
    })

    for (let i = 0; i < 3; i++) {
      const addBtn = wrapper.findAll('button').find(b => b.text().includes('admin.channels.form.addTier'))
      expect(addBtn).toBeDefined()
      await addBtn!.trigger('click')
      const emitted = wrapper.emitted('update')!
      entry = emitted[emitted.length - 1][0] as PricingFormEntry
      await wrapper.setProps({ entry })
    }

    expect(entry.intervals.map(iv => iv.tier_label)).toEqual(['1K', '2K', '4K'])
  })
})
