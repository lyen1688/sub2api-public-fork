package service

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/domain"
)

// MediaEndpoint 标识媒体网关支持的标准化能力端点。
// 后续新增视频/语音媒体供应商时，按需扩展对应常量即可实现声明式挂接。
type MediaEndpoint string

const (
	MediaEndpointImagesGenerations      MediaEndpoint = "images/generations"
	MediaEndpointImagesEdits            MediaEndpoint = "images/edits"
	MediaEndpointImagesGenerationsAsync MediaEndpoint = "images/generations/async"
	MediaEndpointImagesEditsAsync       MediaEndpoint = "images/edits/async"
	// 预留视频与语音端点常量，二期接入视频/语音媒体供应商时直接复用。
	MediaEndpointVideosGenerations MediaEndpoint = "videos/generations"
	MediaEndpointVideosTasks       MediaEndpoint = "videos/tasks"
	MediaEndpointAudioSpeech       MediaEndpoint = "audio/speech"
)

// MediaRequestMeta 是媒体请求单次解析后的轻量元数据，供安全审计、余额在途预留与创作记录共用。
type MediaRequestMeta struct {
	Model          string
	Prompt         string
	Size           string
	SizeTier       string
	InputImages    int
	ExpectedOutput int
	ResponseFormat string
	Stream         bool
	Multipart      bool
	ModerationBody []byte
}

// MediaProvider 描述一个可插拔的专属媒体平台（图片 / 视频 / 语音）。
// 网关通过平台 ID 进行 O(1) 查找分发，绝不回退遍历文本模型。
type MediaProvider interface {
	Platform() string
	Category() domain.PlatformCategory
	DefaultBaseURL() string
	DefaultModels() []string
	SupportsEndpoint(endpoint MediaEndpoint) bool
	// MatchModelPrefix 用于组合分组无显式路由时的快速模型前缀归属判定。
	MatchModelPrefix(normalizedModel string) bool
	// PrefersUpstreamURL 表示上游返回官方临时 URL 时是否直接透传而跳过 R2 转存。
	PrefersUpstreamURL() bool
	// ParseRequestMeta 单次解析请求体，提取模型、提示词、输入图张数、分辨率档位等。
	ParseRequestMeta(contentType string, body []byte) (*MediaRequestMeta, error)
}

type mediaRegistrySnapshot struct {
	providers map[string]MediaProvider
	order     []string
}

var (
	mediaRegistryWriteMu sync.Mutex
	mediaRegistrySnap    atomic.Pointer[mediaRegistrySnapshot]
)

func init() {
	mediaRegistrySnap.Store(&mediaRegistrySnapshot{
		providers: map[string]MediaProvider{},
		order:     []string{},
	})
}

func currentMediaRegistry() *mediaRegistrySnapshot {
	if snap := mediaRegistrySnap.Load(); snap != nil {
		return snap
	}
	return &mediaRegistrySnapshot{}
}

// RegisterMediaProvider 注册或覆盖一个媒体供应商。应在 init() 或启动阶段调用；
// 采用写时复制更新不可变快照，保证网关路由与选号热路径 100% 无锁读取。
func RegisterMediaProvider(provider MediaProvider) {
	if provider == nil {
		return
	}
	platform := strings.TrimSpace(provider.Platform())
	if platform == "" {
		return
	}
	mediaRegistryWriteMu.Lock()
	defer mediaRegistryWriteMu.Unlock()
	prev := currentMediaRegistry()
	nextProviders := make(map[string]MediaProvider, len(prev.providers)+1)
	maps.Copy(nextProviders, prev.providers)
	nextOrder := slices.Clone(prev.order)
	if _, exists := nextProviders[platform]; !exists {
		nextOrder = append(nextOrder, platform)
	}
	nextProviders[platform] = provider
	mediaRegistrySnap.Store(&mediaRegistrySnapshot{
		providers: nextProviders,
		order:     nextOrder,
	})
}

// LookupMediaProvider 无锁 O(1) 按平台 ID 查找已注册的媒体供应商。
func LookupMediaProvider(platform string) (MediaProvider, bool) {
	snap := currentMediaRegistry()
	p, ok := snap.providers[strings.TrimSpace(platform)]
	return p, ok
}

// ListMediaProviders 按注册顺序返回全部已注册媒体供应商。
func ListMediaProviders() []MediaProvider {
	snap := currentMediaRegistry()
	out := make([]MediaProvider, 0, len(snap.order))
	for _, id := range snap.order {
		if p, ok := snap.providers[id]; ok {
			out = append(out, p)
		}
	}
	return out
}

// ListMediaProvidersByCategory 按模型大类返回已注册的媒体供应商。
func ListMediaProvidersByCategory(cat domain.PlatformCategory) []MediaProvider {
	snap := currentMediaRegistry()
	out := make([]MediaProvider, 0, len(snap.order))
	for _, id := range snap.order {
		if p, ok := snap.providers[id]; ok && p.Category() == cat {
			out = append(out, p)
		}
	}
	return out
}

// DetectMediaPlatformByModel 根据已注册媒体供应商的声明式前缀规则无锁快速判定模型归属平台。
// 仅检查媒体注册表不可变快照（数量极少且按前缀 O(1) 判定），不触发任何锁或文本模型遍历。
func DetectMediaPlatformByModel(normalizedModel string) (string, bool) {
	normalizedModel = strings.ToLower(strings.TrimSpace(normalizedModel))
	if normalizedModel == "" {
		return "", false
	}
	snap := currentMediaRegistry()
	for _, id := range snap.order {
		if p, ok := snap.providers[id]; ok && p.MatchModelPrefix(normalizedModel) {
			return p.Platform(), true
		}
	}
	return "", false
}

const adminCategoryFilterPrefix = "__category_:"

// AdminCategoryPlatformFilter 解析管理后台列表传入的类目伪平台参数（如 "__category_:text"、"__category_:video"），
// 返回该类目下的全部具体平台列表，使服务端分页计数与筛选精确一致。
func AdminCategoryPlatformFilter(rawPlatform string, includeComposite bool) ([]string, bool) {
	trimmed := strings.TrimSpace(rawPlatform)
	if !strings.HasPrefix(trimmed, adminCategoryFilterPrefix) {
		return nil, false
	}
	cat := domain.PlatformCategory(strings.TrimPrefix(trimmed, adminCategoryFilterPrefix))
	if !domain.IsValidPlatformCategory(cat) {
		return nil, true
	}
	platforms := domain.PlatformIDsByCategory(cat)
	if includeComposite && cat == domain.PlatformCategoryText {
		platforms = append(platforms, PlatformComposite)
	}
	return platforms, true
}
