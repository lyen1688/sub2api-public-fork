export default {
  mediaCreations: {
    title: '创作记录',
    description: '统一查看图片（及后续视频）的同步生成与异步任务记录、实时进度与作品预览。',
    refresh: '刷新',
    expiryNoticeTitle: '作品链接有效期提示：',
    expiryNoticeBody: '生成的作品链接均为临时链接（官方直链通常有效期约 24 小时，对象存储临时链接约 24～72 小时），请及时下载保存到本地。历史记录元数据默认保留 {days} 天。',
    tabs: {
      all: '全部',
      image: '图片',
      video: '视频',
      reserved: '预留'
    },
    modes: {
      all: '全部模式',
      sync: '同步调用',
      async: '异步任务',
      syncShort: '同步',
      asyncShort: '异步'
    },
    status: {
      all: '全部状态',
      queued: '排队中',
      processing: '生成中',
      succeeded: '已完成',
      failed: '失败',
      indeterminate: '状态未知'
    },
    modelPlaceholder: '按模型筛选，如 seedream-5-5',
    search: '查询',
    videoReservedTitle: '视频创作模型即将上线',
    videoReservedDesc: '视频类目入口与存储链路已预留就绪，接入视频模型后，您的同步/异步视频作品及生成进度将统一展示在此处。',
    loading: '正在加载创作记录...',
    emptyTitle: '暂无创作记录',
    emptyDesc: '通过 Seedream 或异步生图接口生成作品后，将自动出现在此处。',
    asyncGenerating: '异步生成中（{progress}%）',
    defaultTaskError: '任务未成功返回作品',
    expiredTitle: '临时链接已过期或不可访问',
    expiredHint: '请以本地已保存文件为准',
    inlineOmitted: '本次响应未生成可预览外链（如 inline base64）',
    totalImages: '共 {count} 张',
    meta: {
      size: '尺寸: {size}',
      inputImages: '输入图: {count} 张',
      outputImages: '输出: {count} 张',
      rate: '倍率: {rate}x',
      duration: '耗时: {sec}s'
    },
    actions: {
      view: '查看作品',
      copyUrl: '复制链接',
      download: '下载',
      delete: '删除'
    },
    preview: {
      titleSuffix: '作品预览',
      unavailable: '链接不可用或已过期',
      itemIndex: '第 {index} 张',
      baseLayer: '底图 (z:0)',
      layerItem: '图层 #{z}',
      promptLabel: '提示词：',
      sourceLabel: '来源：',
      sourceR2: '对象存储链接',
      sourceUpstream: '官方临时链接'
    },
    expiry: {
      saveSoon: '临时链接请及时保存',
      expired: '链接已过期',
      inHours: '约 {hours} 小时后过期',
      inMinutes: '约 {mins} 分钟后过期'
    },
    toast: {
      loadFailed: '加载创作记录失败',
      copied: '已复制作品链接',
      copyFailed: '复制失败，请手动打开下载',
      deleted: '已删除创作记录',
      deleteFailed: '删除失败'
    }
  },
  mediaAdmin: {
    defaultRateLabel: '默认倍率',
    accountModal: {
      mediaSectionTitle: '图片 / 视频模型专属平台',
      videoReservedBadge: '视频类目预留中',
      imageBadge: '图片'
    },
    categories: {
      all: '全部类目',
      text: '文本模型',
      image: '图片模型',
      video: '视频模型',
      reserved: '预留',
      videoReservedHint: '视频模型类目已预留，敬请期待',
      channelVideoReservedDesc: '视频模型类目入口已预留，首期暂未开放专属视频厂商，后续接入后可直接在此处勾选配置。'
    },
    pricing: {
      perInputImagePrice: '输入图按张单价 ($/张，可选)',
      perInputImagePlaceholder: '如 0.05',
      freeInputImageCount: '免费输入图张数（可选）',
      applySeedreamPreset: '一键填入 Seedream 四档阶梯 (1K/1.5K/2K/3K)',
      pixelTierHint: '填写最小/最大像素时按单张输出图总像素 P=宽×高 精准匹配（支持 1K / 1.5K / 2K / 3K 四档独立定价及多图混合尺寸逐张累加）；像素留空时按分辨率标签匹配。',
      tierResolution: '分辨率 / 档位',
      minPixels: '最小像素 (可选)',
      maxPixels: '最大像素',
      unlimited: '不限',
      perOutputImagePrice: '单张输出价'
    },
    modelRates: {
      title: '模型级独立倍率（可选）',
      hintPrefix: '未单独设置的模型自动沿用当前有效默认倍率（{rate}）；创建密钥时将自动按区间展示：',
      addButton: '+ 添加模型倍率',
      quickFill: '快捷填入：',
      modelPlaceholder: '模型 ID，例如 doubao-seedream-5-5-261028',
      remove: '删除',
      errors: {
        emptyModel: '请填写模型 ID 或删除空行',
        wildcardForbidden: '模型独立倍率不支持通配符 *',
        duplicateModel: '模型 ID 重复（忽略大小写）：{model}',
        invalidRate: '模型 {model} 的倍率必须为 0 ~ 1000 之间的有效数字'
      }
    },
    storage: {
      videoPrefix: '视频对象 Key 前缀（预留）',
      preferUpstreamUrl: '优先直出上游官方临时 URL（有官方 URL 时不下载不写 R2，仅无 URL 时按需转存）'
    },
    seedreamTest: {
      sizeLabel: '生图尺寸 / 画幅比例',
      customSizePlaceholder: '输入宽x高，例如 2200x1800（256~8192）',
      responseFormatLabel: '结果返回方式',
      responseFormatUrl: '官方临时 URL（默认）',
      responseFormatB64: 'Base64 内联 (b64_json)',
      outputFormatLabel: '图片编码格式',
      outputFormatAuto: '模型默认',
      watermarkLabel: '官方水印',
      watermarkOff: '关闭水印（默认）',
      watermarkOn: '保留水印',
      streamLabel: '传输模式',
      streamOff: '非流式 JSON（默认）',
      streamOn: '流式 SSE (stream)',
      quickPromptsLabel: '快捷示例词：',
      clearImage: '清除',
      openOriginal: '打开原图',
      sizes: {
        tier2k: '2K 标准自动（推荐）',
        tier1k: '1K 快速低耗（≤140万像素）',
        tier3k: '3K 超清大图（>463万像素）',
        s2048x2048: '2048×2048 · 1:1 正方形 (2K)',
        s2304x1728: '2304×1728 · 4:3 横版 (2K)',
        s1728x2304: '1728×2304 · 3:4 竖版 (2K)',
        s2496x1664: '2496×1664 · 3:2 摄影横版 (2K)',
        s1664x2496: '1664×2496 · 2:3 摄影竖版 (2K)',
        s2560x1440: '2560×1440 · 16:9 宽屏 (2K)',
        s1440x2560: '1440×2560 · 9:16 手机竖屏 (2K)',
        s3024x1296: '3024×1296 · 21:9 电影超宽屏 (2K)',
        s1920x1080: '1920×1080 · 16:9 全高清 (1.5K)',
        s1536x1024: '1536×1024 · 3:2 横版 (1.5K)',
        s1024x1024: '1024×1024 · 1:1 正方形 (1K)',
        s1280x720: '1280×720 · 16:9 横版 (1K)',
        s3072x3072: '3072×3072 · 1:1 超清正方 (3K)',
        s3840x2160: '3840×2160 · 16:9 4K UHD (3K)',
        adaptive: 'adaptive · 模型自适应画幅',
        custom: '自定义像素尺寸 (宽x高)...'
      },
      presets: {
        catLabel: '宇航员橘猫',
        catPrompt: '一只戴着宇航员头盔的可爱橘猫贴纸，柔和干净的浅色背景，精致插画细节',
        cyberLabel: '赛博雨夜街景',
        cyberPrompt: '霓虹闪烁的未来东方赛博朋克雨夜街道，湿润地面倒映光影，电影级广角构图，超高细节',
        productLabel: '极简电商摄影',
        productPrompt: '一瓶通透的琥珀色玻璃香水摆放在天然米色洞石台面上，清晨柔和侧逆光与植物阴影，商业静物摄影',
        inkLabel: '国风水墨山水',
        inkPrompt: '云雾缭绕的千里江山青绿水墨画卷，孤舟泛于碧波之上，留白意境，宋代美学质感'
      }
    }
  }
}
