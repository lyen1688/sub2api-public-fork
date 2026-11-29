import { describe, expect, it, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import zhMediaGateway from '@/i18n/locales/zh/mediaGateway'
import enMediaGateway from '@/i18n/locales/en/mediaGateway'
import CreationHistoryView from '../CreationHistoryView.vue'

const testI18n = createI18n({
  legacy: false,
  locale: 'zh',
  messages: {
    zh: { ...zhMediaGateway },
    en: { ...enMediaGateway }
  }
})

const listCreationsMock = vi.fn()
const deleteCreationMock = vi.fn()

vi.mock('@/api/customCreations', () => ({
  listCreations: (...args: unknown[]) => listCreationsMock(...args),
  deleteCreation: (...args: unknown[]) => deleteCreationMock(...args)
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn()
  })
}))

describe('CreationHistoryView', () => {
  beforeEach(() => {
    listCreationsMock.mockReset()
    deleteCreationMock.mockReset()
  })

  it('展示同步/异步创作记录、异步进度条与过期链接提示', async () => {
    const future = new Date(Date.now() + 3 * 3600 * 1000).toISOString()
    const expired = new Date(Date.now() - 3600 * 1000).toISOString()
    listCreationsMock.mockResolvedValue({
      items: [
        {
          id: 1,
          user_id: 10,
          api_key_id: 1,
          platform: 'seedream',
          media_type: 'image',
          mode: 'sync',
          requested_model: 'doubao-seedream-5-5-261028',
          upstream_model: 'doubao-seedream-5-5-261028',
          prompt_summary: 'a red apple',
          size: '2496x1664',
          input_image_count: 1,
          output_count: 1,
          status: 'succeeded',
          progress: 100,
          assets: [
            {
              url: 'https://ark.example.com/a.png',
              source: 'upstream_url',
              size: '2496x1664',
              expires_at: future
            }
          ],
          rate_multiplier: 0.4,
          total_cost: 0.05,
          actual_cost: 0.02,
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString()
        },
        {
          id: 2,
          user_id: 10,
          api_key_id: 1,
          platform: 'openai',
          media_type: 'image',
          mode: 'async',
          task_id: 'imgtask_123',
          requested_model: 'gpt-image-2',
          status: 'processing',
          progress: 40,
          input_image_count: 0,
          output_count: 0,
          assets: [],
          rate_multiplier: 1,
          total_cost: 0,
          actual_cost: 0,
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString()
        },
        {
          id: 3,
          user_id: 10,
          api_key_id: 1,
          platform: 'seedream',
          media_type: 'image',
          mode: 'sync',
          requested_model: 'doubao-seedream-5-5-261028',
          status: 'succeeded',
          progress: 100,
          input_image_count: 0,
          output_count: 1,
          assets: [
            {
              url: 'https://ark.example.com/old.png',
              source: 'upstream_url',
              expires_at: expired
            }
          ],
          rate_multiplier: 0.6,
          total_cost: 0.04,
          actual_cost: 0.024,
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString()
        }
      ],
      total: 3,
      page: 1,
      page_size: 18,
      pages: 1,
      retention_days: 30
    })

    const wrapper = mount(CreationHistoryView, {
      global: {
        plugins: [testI18n],
        stubs: {
          AppLayout: { template: '<div><slot /></div>' },
          BaseDialog: { template: '<div><slot /></div>' },
          Pagination: true,
          Icon: true
        }
      }
    })
    await flushPromises()

    const text = wrapper.text()
    expect(text).toContain('作品链接有效期提示')
    expect(text).toContain('doubao-seedream-5-5-261028')
    expect(text).toContain('异步生成中（40%）')
    expect(text).toContain('临时链接已过期或不可访问')
    expect(text).toContain('输入图: 1 张')
    expect(text).toContain('倍率: 0.4x')
    wrapper.unmount()
  })

  it('手动刷新期间触发定时轮询不会导致刷新按钮 loading 永久卡死', async () => {
    vi.useFakeTimers()
    try {
      const processingPage = {
        items: [
          {
            id: 20,
            user_id: 10,
            api_key_id: 1,
            platform: 'seedream',
            media_type: 'image',
            mode: 'async',
            task_id: 'imgtask_poll',
            requested_model: 'doubao-seedream-5-5-261028',
            status: 'processing',
            progress: 20,
            input_image_count: 0,
            output_count: 0,
            assets: [],
            rate_multiplier: 1,
            total_cost: 0,
            actual_cost: 0,
            created_at: new Date().toISOString(),
            updated_at: new Date().toISOString()
          }
        ],
        total: 1,
        page: 1,
        page_size: 18,
        pages: 1,
        retention_days: 30
      }

      let resolveManual!: (val: typeof processingPage) => void
      listCreationsMock
        .mockResolvedValueOnce(processingPage)
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolveManual = resolve
            })
        )

      const wrapper = mount(CreationHistoryView, {
        global: {
          plugins: [testI18n],
          stubs: {
            AppLayout: { template: '<div><slot /></div>' },
            BaseDialog: { template: '<div><slot /></div>' },
            Pagination: true,
            Icon: true
          }
        }
      })
      await flushPromises()

      const refreshBtn = wrapper.findAll('button').find((b) => b.text().includes('刷新'))
      expect(refreshBtn).toBeTruthy()
      expect(refreshBtn!.attributes('disabled')).toBeUndefined()

      await refreshBtn!.trigger('click')
      expect(refreshBtn!.attributes('disabled')).toBeDefined()

      // 手动刷新尚未完成时推进 5 秒定时器，不应并发启动静默轮询或卡死 loading
      await vi.advanceTimersByTimeAsync(5000)
      expect(listCreationsMock).toHaveBeenCalledTimes(2)

      resolveManual(processingPage)
      await flushPromises()
      expect(refreshBtn!.attributes('disabled')).toBeUndefined()
      wrapper.unmount()
    } finally {
      vi.useRealTimers()
    }
  })

  it('页面仅有已完成记录时响应式时钟自动刷新链接过期倒计时与按钮状态', async () => {
    vi.useFakeTimers()
    try {
      const baseNow = new Date('2026-11-28T12:00:00Z')
      vi.setSystemTime(baseNow)
      const expiresIn90s = new Date(baseNow.getTime() + 90 * 1000).toISOString()

      listCreationsMock.mockResolvedValue({
        items: [
          {
            id: 30,
            user_id: 10,
            api_key_id: 1,
            platform: 'seedream',
            media_type: 'image',
            mode: 'sync',
            requested_model: 'doubao-seedream-5-5-261028',
            upstream_model: 'doubao-seedream-5-5-261028',
            status: 'succeeded',
            progress: 100,
            input_image_count: 0,
            output_count: 1,
            assets: [
              {
                url: 'https://ark.example.com/short-lived.png',
                source: 'upstream_url',
                expires_at: expiresIn90s
              }
            ],
            rate_multiplier: 1,
            total_cost: 0.04,
            actual_cost: 0.04,
            created_at: baseNow.toISOString(),
            updated_at: baseNow.toISOString()
          }
        ],
        total: 1,
        page: 1,
        page_size: 18,
        pages: 1,
        retention_days: 30
      })

      const wrapper = mount(CreationHistoryView, {
        global: {
          plugins: [testI18n],
          stubs: {
            AppLayout: { template: '<div><slot /></div>' },
            BaseDialog: { template: '<div><slot /></div>' },
            Pagination: true,
            Icon: true
          }
        }
      })
      await flushPromises()

      expect(wrapper.text()).toContain('约 1 分钟后过期')
      expect(wrapper.find('a[download]').exists()).toBe(true)
      expect(listCreationsMock).toHaveBeenCalledTimes(1)

      // 推进 2 分钟：无需触发网络轮询，倒计时自动变为已过期且隐藏下载链接
      await vi.advanceTimersByTimeAsync(120 * 1000)
      await flushPromises()

      expect(listCreationsMock).toHaveBeenCalledTimes(1)
      expect(wrapper.text()).not.toContain('约 1 分钟后过期')
      expect(wrapper.text()).toContain('临时链接已过期或不可访问')
      expect(wrapper.find('a[download]').exists()).toBe(false)
      wrapper.unmount()
    } finally {
      vi.useRealTimers()
    }
  })

  it('b64_json 内联省略记录展示 Base64 提示而非临时链接已过期', async () => {
    const nowIso = new Date('2026-11-28T15:17:44Z').toISOString()
    listCreationsMock.mockResolvedValue({
      items: [
        {
          id: 31,
          user_id: 10,
          api_key_id: 43,
          platform: 'seedream',
          media_type: 'image',
          mode: 'sync',
          requested_model: 'doubao-seedream-5-5-261028',
          upstream_model: 'doubao-seedream-5-5-261028',
          size: '1280x720',
          status: 'succeeded',
          progress: 100,
          input_image_count: 0,
          output_count: 1,
          assets: [
            {
              url: '',
              source: 'inline_omitted'
            }
          ],
          rate_multiplier: 0.6,
          created_at: nowIso,
          updated_at: nowIso
        }
      ],
      total: 1,
      page: 1,
      page_size: 18,
      pages: 1,
      retention_days: 30
    })

    const wrapper = mount(CreationHistoryView, {
      global: {
        plugins: [testI18n],
        stubs: {
          AppLayout: { template: '<div><slot /></div>' },
          BaseDialog: { template: '<div><slot /></div>' },
          Pagination: true,
          Icon: true
        }
      }
    })
    await flushPromises()

    expect(wrapper.text()).toContain(zhMediaGateway.mediaCreations.inlineOmitted)
    expect(wrapper.text()).not.toContain(zhMediaGateway.mediaCreations.expiredTitle)
    wrapper.unmount()
  })

  it('透明背景作品启用棋盘格衬底，图层拆分预览展示底图与图层角标', async () => {
    const future = new Date(Date.now() + 3 * 3600 * 1000).toISOString()
    listCreationsMock.mockResolvedValue({
      items: [
        {
          id: 41,
          user_id: 10,
          api_key_id: 1,
          platform: 'seedream',
          media_type: 'image',
          mode: 'async',
          requested_model: 'seedream-5-5',
          upstream_model: 'doubao-seedream-5-5-261028',
          status: 'succeeded',
          progress: 100,
          input_image_count: 1,
          output_count: 2,
          assets: [
            {
              url: 'https://ark.example.com/layer1.png',
              source: 'upstream_url',
              size: '1166x899',
              background: 'transparent',
              z_index: 1,
              name: 'Title Text',
              expires_at: future
            },
            {
              url: 'https://ark.example.com/base.png',
              source: 'upstream_url',
              size: '1778x998',
              background: 'opaque',
              z_index: 0,
              expires_at: future
            }
          ],
          rate_multiplier: 0.6,
          total_cost: 0.31,
          actual_cost: 0.186,
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString()
        }
      ],
      total: 1,
      page: 1,
      page_size: 18,
      pages: 1,
      retention_days: 30
    })

    const wrapper = mount(CreationHistoryView, {
      global: {
        plugins: [testI18n],
        stubs: {
          AppLayout: { template: '<div><slot /></div>' },
          BaseDialog: { template: '<div><slot /></div>' },
          Pagination: true,
          Icon: true
        }
      }
    })
    await flushPromises()

    expect(wrapper.find('.creation-checkerboard').exists()).toBe(true)
    await wrapper.find('img').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('图层 #1 · Title Text (1166x899)')
    expect(wrapper.text()).toContain('底图 (z:0) (1778x998)')
    wrapper.unmount()
  })
})
