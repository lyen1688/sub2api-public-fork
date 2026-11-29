export default {
  mediaCreations: {
    title: 'Creations',
    description: 'View synchronous and asynchronous image (and upcoming video) generation records, live progress, and previews.',
    refresh: 'Refresh',
    expiryNoticeTitle: 'Link Expiration Notice: ',
    expiryNoticeBody: 'Generated media links are temporary (official URLs typically last ~24h, object storage signed URLs ~24–72h). Please download and save your works promptly. Metadata is retained for {days} days.',
    tabs: {
      all: 'All',
      image: 'Images',
      video: 'Videos',
      reserved: 'Soon'
    },
    modes: {
      all: 'All Modes',
      sync: 'Sync',
      async: 'Async Task',
      syncShort: 'Sync',
      asyncShort: 'Async'
    },
    status: {
      all: 'All Status',
      queued: 'Queued',
      processing: 'Generating',
      succeeded: 'Succeeded',
      failed: 'Failed',
      indeterminate: 'Indeterminate'
    },
    modelPlaceholder: 'Filter by model, e.g. seedream-5-5',
    search: 'Search',
    videoReservedTitle: 'Video Generation Coming Soon',
    videoReservedDesc: 'Video category and storage pipelines are ready. Once video models are connected, your sync/async video creations will appear here.',
    loading: 'Loading creations...',
    emptyTitle: 'No creation records yet',
    emptyDesc: 'Works generated via Seedream or async image endpoints will appear here automatically.',
    asyncGenerating: 'Generating ({progress}%)',
    defaultTaskError: 'Task did not return any output media',
    expiredTitle: 'Temporary link expired or unavailable',
    expiredHint: 'Please refer to your locally saved copy',
    inlineOmitted: 'No external preview URL recorded (e.g. inline base64)',
    totalImages: '{count} images',
    meta: {
      size: 'Size: {size}',
      inputImages: 'Input: {count}',
      outputImages: 'Output: {count}',
      rate: 'Rate: {rate}x',
      duration: 'Time: {sec}s'
    },
    actions: {
      view: 'Preview',
      copyUrl: 'Copy Link',
      download: 'Download',
      delete: 'Delete'
    },
    preview: {
      titleSuffix: 'Preview',
      unavailable: 'Link unavailable or expired',
      itemIndex: '#{index}',
      baseLayer: 'Base (z:0)',
      layerItem: 'Layer #{z}',
      promptLabel: 'Prompt: ',
      sourceLabel: 'Source: ',
      sourceR2: 'Object Storage URL',
      sourceUpstream: 'Official Temp URL'
    },
    expiry: {
      saveSoon: 'Temporary link — save promptly',
      expired: 'Link expired',
      inHours: 'Expires in ~{hours}h',
      inMinutes: 'Expires in ~{mins}m'
    },
    toast: {
      loadFailed: 'Failed to load creation records',
      copied: 'Copied media link',
      copyFailed: 'Copy failed, please open and download manually',
      deleted: 'Creation record deleted',
      deleteFailed: 'Failed to delete creation record'
    }
  },
  mediaAdmin: {
    defaultRateLabel: 'Default rate',
    accountModal: {
      mediaSectionTitle: 'Image / Video Dedicated Platforms',
      videoReservedBadge: 'Video reserved',
      imageBadge: 'Image'
    },
    categories: {
      all: 'All Categories',
      text: 'Text Models',
      image: 'Image Models',
      video: 'Video Models',
      reserved: 'Reserved',
      videoReservedHint: 'Video model category is reserved — stay tuned',
      channelVideoReservedDesc: 'Video model category is reserved. Once dedicated video providers are connected, you can select and configure them here.'
    },
    pricing: {
      perInputImagePrice: 'Per-Input Image Price ($/img, optional)',
      perInputImagePlaceholder: 'e.g. 0.05',
      freeInputImageCount: 'Free Input Images (optional)',
      applySeedreamPreset: 'Fill Seedream 4-Tier Preset (1K/1.5K/2K/3K)',
      pixelTierHint: 'When min/max pixels are set, output images match by total pixels P=W×H (supports separate 1K / 1.5K / 2K / 3K pricing & multi-layer breakdown); leave blank to match by tier label.',
      tierResolution: 'Resolution / Tier',
      minPixels: 'Min Pixels (opt)',
      maxPixels: 'Max Pixels',
      unlimited: 'No limit',
      perOutputImagePrice: 'Per-Image Output'
    },
    modelRates: {
      title: 'Per-Model Rate Multipliers (Optional)',
      hintPrefix: 'Unlisted models inherit the effective default rate ({rate}); displayed as a range when creating keys:',
      addButton: '+ Add Model Rate',
      quickFill: 'Quick add:',
      modelPlaceholder: 'Model ID, e.g. doubao-seedream-5-5-261028',
      remove: 'Remove',
      errors: {
        emptyModel: 'Enter a model ID or remove the empty row',
        wildcardForbidden: 'Wildcard * is not supported in per-model rates',
        duplicateModel: 'Duplicate model ID (case-insensitive): {model}',
        invalidRate: 'Rate for {model} must be a valid number between 0 and 1000'
      }
    },
    storage: {
      videoPrefix: 'Video Object Key Prefix (Reserved)',
      preferUpstreamUrl: 'Prefer direct upstream URLs (pass through valid upstream URLs without downloading/uploading to R2)'
    },
    seedreamTest: {
      sizeLabel: 'Image Size / Aspect Ratio',
      customSizePlaceholder: 'Enter WxH, e.g. 2200x1800 (256~8192)',
      responseFormatLabel: 'Response Format',
      responseFormatUrl: 'Upstream Signed URL (Default)',
      responseFormatB64: 'Inline Base64 (b64_json)',
      outputFormatLabel: 'Image Format',
      outputFormatAuto: 'Model Default',
      watermarkLabel: 'Watermark',
      watermarkOff: 'Disabled (Default)',
      watermarkOn: 'Enabled',
      streamLabel: 'Transport Mode',
      streamOff: 'Standard JSON (Default)',
      streamOn: 'SSE Stream (stream)',
      quickPromptsLabel: 'Quick presets:',
      clearImage: 'Clear',
      openOriginal: 'Open Original',
      sizes: {
        tier2k: '2K Standard Auto (Recommended)',
        tier1k: '1K Fast & Light (≤1.4M px)',
        tier3k: '3K Ultra HD (>4.63M px)',
        s2048x2048: '2048×2048 · 1:1 Square (2K)',
        s2304x1728: '2304×1728 · 4:3 Landscape (2K)',
        s1728x2304: '1728×2304 · 3:4 Portrait (2K)',
        s2496x1664: '2496×1664 · 3:2 Photo Landscape (2K)',
        s1664x2496: '1664×2496 · 2:3 Photo Portrait (2K)',
        s2560x1440: '2560×1440 · 16:9 Widescreen (2K)',
        s1440x2560: '1440×2560 · 9:16 Vertical (2K)',
        s3024x1296: '3024×1296 · 21:9 Ultrawide (2K)',
        s1920x1080: '1920×1080 · 16:9 Full HD (1.5K)',
        s1536x1024: '1536×1024 · 3:2 Landscape (1.5K)',
        s1024x1024: '1024×1024 · 1:1 Square (1K)',
        s1280x720: '1280×720 · 16:9 HD (1K)',
        s3072x3072: '3072×3072 · 1:1 Ultra Square (3K)',
        s3840x2160: '3840×2160 · 16:9 4K UHD (3K)',
        adaptive: 'adaptive · Model Adaptive',
        custom: 'Custom Dimensions (WxH)...'
      },
      presets: {
        catLabel: 'Astronaut Cat',
        catPrompt: 'Generate a cute orange cat astronaut sticker on a clean pastel background with crisp illustration details.',
        cyberLabel: 'Cyberpunk Rain',
        cyberPrompt: 'Neon-lit futuristic cyberpunk street on a rainy night, reflections on wet pavement, cinematic wide shot, ultra detailed.',
        productLabel: 'Product Studio',
        productPrompt: 'A translucent amber glass perfume bottle on natural beige travertine stone with warm morning sunlight and botanical shadows.',
        inkLabel: 'Ink Landscape',
        inkPrompt: 'Misty turquoise and ink-wash Chinese mountain landscape with a lone boat on calm water, Song dynasty aesthetic.'
      }
    }
  }
}
