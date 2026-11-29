import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import AccountActionMenu from '../AccountActionMenu.vue'
import { BUILTIN_PLATFORM_CATALOG, resetPlatformCatalog, setPlatformCatalog } from '@/constants/platformCatalog'
import type { Account } from '@/types'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key,
    }),
  }
})

function makeAccount(overrides: Partial<Account>): Account {
  return {
    id: 1,
    name: 'account',
    platform: 'openai',
    type: 'apikey',
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: true,
    created_at: '2026-06-13T00:00:00Z',
    updated_at: '2026-06-13T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    ...overrides,
  }
}

const anchorRect = new DOMRect(100, 100, 24, 24)
const getBodyText = () => document.body.textContent ?? ''
const getBodyButtons = () => Array.from(document.body.querySelectorAll('button'))

describe('AccountActionMenu media platform connection test visibility', () => {
  afterEach(() => {
    resetPlatformCatalog()
  })

  it('Seedream 账号显示测试连接菜单项并支持点击触发 test 事件', async () => {
    const seedreamAccount = makeAccount({ platform: 'seedream', type: 'apikey' })
    const wrapper = mount(AccountActionMenu, {
      props: { show: true, account: seedreamAccount, anchorRect },
      attachTo: document.body,
    })

    expect(getBodyText()).toContain('admin.accounts.testConnection')
    expect(getBodyText()).toContain('admin.scheduledTests.schedule')

    const testBtn = getBodyButtons().find((b) => b.textContent?.includes('admin.accounts.testConnection'))
    expect(testBtn).toBeDefined()
    testBtn!.click()
    await wrapper.vm.$nextTick()

    expect(wrapper.emitted('test')).toHaveLength(1)
    expect(wrapper.emitted('close')).toHaveLength(1)
    wrapper.unmount()
  })

  it('其他未适配连接测试的 media 网关平台隐藏测试连接与定时测试菜单项', () => {
    setPlatformCatalog({
      ...BUILTIN_PLATFORM_CATALOG,
      platforms: [
        ...BUILTIN_PLATFORM_CATALOG.platforms,
        {
          id: 'custom_video',
          display_name: 'Custom Video',
          gateway: 'media',
          category: 'video',
          cn_provider: false,
        },
      ],
    })

    const videoAccount = makeAccount({ platform: 'custom_video', type: 'apikey' })
    const wrapper = mount(AccountActionMenu, {
      props: { show: true, account: videoAccount, anchorRect },
      attachTo: document.body,
    })

    expect(getBodyText()).not.toContain('admin.accounts.testConnection')
    expect(getBodyText()).not.toContain('admin.scheduledTests.schedule')
    expect(getBodyText()).toContain('admin.accounts.viewStats')
    wrapper.unmount()
  })
})
