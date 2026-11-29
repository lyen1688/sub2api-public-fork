package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// SeedreamDefaultModelID 为火山方舟 Seedream 5.5 官方发布模型 ID。
	SeedreamDefaultModelID = "doubao-seedream-5-5-261028"
	// seedreamDefaultURLExpiry 火山方舟 TOS 官方临时链接默认有效期（24 小时）。
	seedreamDefaultURLExpiry       = 24 * time.Hour
	seedreamMaxMultipartFile       = 30 << 20 // 对齐火山方舟单张参考图上限 30 MiB
	seedreamMaxMultipartTotalBytes = 96 << 20 // 单请求多张参考图总字节硬上限，防止 Base64 膨胀触发容器 OOM
	seedreamMax5xImages            = 10       // Seedream 5.0 / 5.5 官方参考图上限 10 张
	seedreamMaxMultipartImages     = 16
	seedreamMaxMultipartParts      = 64
	seedream55MinPixels            = 921_600
	seedream55MaxPixels            = 8_294_400
)

// ResolveSeedreamModelAlias 将简短模型名（如 seedream-5-5、seedream-5.5）归一化为火山方舟官方发布 Model ID；
// 若已是完整型号或自定义接入点（ep-*）则原样返回。
func ResolveSeedreamModelAlias(model string) string {
	trimmed := strings.TrimSpace(model)
	switch strings.ToLower(trimmed) {
	case "seedream-5-5", "seedream-5.5", "doubao-seedream-5-5", "doubao-seedream-5.5":
		return SeedreamDefaultModelID
	case "seedream-5-0-pro", "seedream-5.0-pro", "doubao-seedream-5-0-pro", "doubao-seedream-5.0-pro":
		return "doubao-seedream-5-0-pro-260628"
	case "seedream-5-0-flash", "seedream-5.0-flash", "doubao-seedream-5-0-flash", "doubao-seedream-5.0-flash":
		return "doubao-seedream-5-0-flash-260915"
	default:
		return trimmed
	}
}

func isSeedream55Model(model string) bool {
	resolved := strings.ToLower(ResolveSeedreamModelAlias(model))
	return strings.HasPrefix(resolved, "doubao-seedream-5-5") ||
		strings.HasPrefix(resolved, "dola-seedream-5-5") ||
		strings.HasPrefix(resolved, "seedream-5-5") ||
		strings.HasPrefix(resolved, "seedream-5.5")
}

func isSeedream5xModel(model string) bool {
	resolved := strings.ToLower(ResolveSeedreamModelAlias(model))
	return strings.HasPrefix(resolved, "doubao-seedream-5-") ||
		strings.HasPrefix(resolved, "dola-seedream-5-") ||
		strings.HasPrefix(resolved, "seedream-5-") ||
		strings.HasPrefix(resolved, "seedream-5.")
}

func seedreamMaxReferenceImagesForModel(model string, isLayerDecomposition bool) int {
	if isLayerDecomposition {
		return 1
	}
	if isSeedream5xModel(model) {
		return seedreamMax5xImages
	}
	return seedreamMaxMultipartImages
}

// SeedreamParsedRequest 保存单次解析后的 Seedream 请求信息。
type SeedreamParsedRequest struct {
	Model          string
	Prompt         string
	Size           string
	SizeTier       string
	InputImages    int
	ExpectedOutput int
	ResponseFormat string
	Stream         bool
	Multipart      bool
	OpenAICompat   bool
	CompatSSEWrap  bool
	// JSONBody 始终为可直接发往火山方舟 /images/generations 的 JSON 请求体。
	JSONBody       []byte
	ModerationBody []byte
}

type seedreamMediaProvider struct{}

func init() {
	RegisterMediaProvider(&seedreamMediaProvider{})
}

func (p *seedreamMediaProvider) Platform() string { return PlatformSeedream }
func (p *seedreamMediaProvider) Category() domain.PlatformCategory {
	return domain.PlatformCategoryImage
}
func (p *seedreamMediaProvider) DefaultBaseURL() string { return DefaultSeedreamBaseURL }
func (p *seedreamMediaProvider) DefaultModels() []string {
	return []string{
		SeedreamDefaultModelID,
		"doubao-seedream-5-0-flash-260915",
		"doubao-seedream-5-0-pro-260628",
		"doubao-seedream-4-0-20260415",
	}
}

func (p *seedreamMediaProvider) SupportsEndpoint(ep MediaEndpoint) bool {
	switch ep {
	case MediaEndpointImagesGenerations,
		MediaEndpointImagesEdits,
		MediaEndpointImagesGenerationsAsync,
		MediaEndpointImagesEditsAsync:
		return true
	default:
		return false
	}
}

func (p *seedreamMediaProvider) MatchModelPrefix(normalizedModel string) bool {
	return strings.HasPrefix(normalizedModel, "doubao-seedream-") ||
		strings.HasPrefix(normalizedModel, "dola-seedream-") ||
		strings.HasPrefix(normalizedModel, "seedream-") ||
		normalizedModel == "seedream"
}

func (p *seedreamMediaProvider) PrefersUpstreamURL() bool { return true }

func (p *seedreamMediaProvider) ParseRequestMeta(contentType string, body []byte) (*MediaRequestMeta, error) {
	parsed, err := ParseSeedreamRequest(contentType, body)
	if err != nil {
		return nil, err
	}
	return &MediaRequestMeta{
		Model:          parsed.Model,
		Prompt:         parsed.Prompt,
		Size:           parsed.Size,
		SizeTier:       parsed.SizeTier,
		InputImages:    parsed.InputImages,
		ExpectedOutput: parsed.ExpectedOutput,
		ResponseFormat: parsed.ResponseFormat,
		Stream:         parsed.Stream,
		Multipart:      parsed.Multipart,
		ModerationBody: parsed.ModerationBody,
	}, nil
}

// ParseSeedreamRequest 解析 Seedream 请求（支持原生 JSON 与 OpenAI multipart/form-data 编辑表单）。
func ParseSeedreamRequest(contentType string, body []byte) (*SeedreamParsedRequest, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, errors.New("request body is empty")
	}
	if mediaType, params, err := mime.ParseMediaType(contentType); err == nil && strings.EqualFold(mediaType, "multipart/form-data") {
		return parseSeedreamMultipartRequest(params["boundary"], body)
	}
	return parseSeedreamJSONRequest(body)
}

// EnsureSeedreamDefaultModelOnOpenAICompat 在纯 Seedream 分组通过 /v1/images/* 接入第三方现成生图工具且请求未传 model 时，
// 自动补齐默认模型 doubao-seedream-5-5-261028（对齐 OpenAI Images API 中 model 可选的历史行为）。
func EnsureSeedreamDefaultModelOnOpenAICompat(contentType string, body []byte) []byte {
	if len(bytes.TrimSpace(body)) == 0 {
		return body
	}
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil && strings.EqualFold(mediaType, "multipart/form-data") {
		return body
	}
	if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return body
	}
	if strings.TrimSpace(gjson.GetBytes(body, "model").String()) != "" {
		return body
	}
	if updated, err := sjson.SetBytes(body, "model", SeedreamDefaultModelID); err == nil {
		return updated
	}
	return body
}

// normalizeSeedreamImageRef 清洗参考图字符串：
// 1. 公网 http(s) 链接保持原样；
// 2. 大写或非标 Data URI（如 data:IMAGE/JPG;charset=utf-8;base64,...）统一转为火山要求的小写 data:image/jpeg;base64,...；
// 3. 第三方工具（SD WebUI / ComfyUI / 脚本）直接传入的无前缀纯 Base64 自动按文件头补齐 data:image/<格式>;base64, 前缀。
func normalizeSeedreamImageRef(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lowerPrefix := strings.ToLower(trimmed[:min(len(trimmed), 16)])
	if strings.HasPrefix(lowerPrefix, "http://") || strings.HasPrefix(lowerPrefix, "https://") {
		return trimmed
	}
	if strings.HasPrefix(lowerPrefix, "data:") {
		comma := strings.IndexByte(trimmed, ',')
		if comma > 5 {
			header := trimmed[5:comma]
			payload := strings.TrimSpace(trimmed[comma+1:])
			if strings.Contains(strings.ToLower(header), ";base64") {
				mt := strings.ToLower(strings.TrimSpace(strings.SplitN(header, ";", 2)[0]))
				if mt == "image/jpg" {
					mt = "image/jpeg"
				}
				if strings.HasPrefix(mt, "image/") {
					return "data:" + mt + ";base64," + payload
				}
			}
		}
		return trimmed
	}
	// 检测常见无前缀纯 Base64 图像魔数
	compact := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, trimmed)
	if len(compact) >= 16 {
		switch {
		case strings.HasPrefix(compact, "iVBORw0KGgo"):
			return "data:image/png;base64," + compact
		case strings.HasPrefix(compact, "/9j/"):
			return "data:image/jpeg;base64," + compact
		case strings.HasPrefix(compact, "UklGR"):
			return "data:image/webp;base64," + compact
		case strings.HasPrefix(compact, "R0lGOD"):
			return "data:image/gif;base64," + compact
		case strings.HasPrefix(compact, "Qk") && len(compact) >= 64:
			return "data:image/bmp;base64," + compact
		}
	}
	return trimmed
}

func normalizeSeedreamExistingImageField(body []byte) []byte {
	existing := gjson.GetBytes(body, "image")
	if !existing.Exists() || existing.Type == gjson.Null {
		return body
	}
	if existing.Type == gjson.String {
		orig := existing.String()
		norm := normalizeSeedreamImageRef(orig)
		if norm != "" && norm != orig {
			if updated, err := sjson.SetBytes(body, "image", norm); err == nil {
				return updated
			}
		}
		return body
	}
	if existing.IsArray() {
		arr := existing.Array()
		changed := false
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			orig := item.String()
			norm := normalizeSeedreamImageRef(orig)
			if norm != orig {
				changed = true
			}
			if norm != "" {
				out = append(out, norm)
			}
		}
		if changed && len(out) > 0 {
			if updated, err := sjson.SetBytes(body, "image", out); err == nil {
				return updated
			}
		}
	}
	return body
}

func parseSeedreamJSONRequest(body []byte) (*SeedreamParsedRequest, error) {
	if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return nil, errors.New("request body must be a JSON object")
	}
	model := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if model == "" {
		return nil, errors.New("model is required")
	}
	normalizedBody, err := normalizeSeedreamOpenAIImagesJSON(body)
	if err != nil {
		return nil, err
	}
	body = normalizeSeedreamExistingImageField(normalizedBody)

	// 默认不添加水印：除非调用方显式将 watermark 设为 true，否则一律自动写入 watermark: false，
	// 防止第三方 OpenAI 兼容生图工具未传该参数时被火山上游默认印上“AI 生成”角标。
	wmVal := gjson.GetBytes(body, "watermark")
	explicitWatermarkTrue := wmVal.Exists() && (wmVal.Type == gjson.True ||
		(wmVal.Type == gjson.String && strings.EqualFold(strings.TrimSpace(wmVal.String()), "true")))
	if explicitWatermarkTrue {
		if wmVal.Type != gjson.True {
			if updated, setErr := sjson.SetBytes(body, "watermark", true); setErr == nil {
				body = updated
			}
		}
	} else {
		if updated, setErr := sjson.SetBytes(body, "watermark", false); setErr == nil {
			body = updated
		}
	}

	prompt := strings.TrimSpace(gjson.GetBytes(body, "prompt").String())
	size := strings.TrimSpace(gjson.GetBytes(body, "size").String())
	responseFormat := strings.TrimSpace(gjson.GetBytes(body, "response_format").String())
	switch strings.ToLower(responseFormat) {
	case "", "url":
		responseFormat = "url"
		if gjson.GetBytes(body, "response_format").Exists() && gjson.GetBytes(body, "response_format").String() != "url" {
			if updated, setErr := sjson.SetBytes(body, "response_format", "url"); setErr == nil {
				body = updated
			}
		}
	case "b64_json", "b64", "base64":
		responseFormat = "b64_json"
		if gjson.GetBytes(body, "response_format").String() != "b64_json" {
			if updated, setErr := sjson.SetBytes(body, "response_format", "b64_json"); setErr == nil {
				body = updated
			}
		}
	}
	stream := gjson.GetBytes(body, "stream").Bool()

	inputImageList := collectSeedreamInputImages(body)
	expectedOutput := extractSeedreamExpectedOutput(body)

	modBody := buildSeedreamModerationBody(model, prompt, inputImageList)
	return &SeedreamParsedRequest{
		Model:          model,
		Prompt:         prompt,
		Size:           size,
		SizeTier:       NormalizeSeedreamSizeTier(size),
		InputImages:    len(inputImageList),
		ExpectedOutput: expectedOutput,
		ResponseFormat: responseFormat,
		Stream:         stream,
		Multipart:      false,
		JSONBody:       body,
		ModerationBody: modBody,
	}, nil
}

// normalizeSeedreamOpenAIImagesJSON 将 OpenAI JSON /v1/images/edits 的 images:[{image_url|url}]
// 以及通用聚合生态常用的 image_urls / image_url 转换为火山方舟原生 image 字段并删除兼容键；
// 遇到仅含 file_id 的项直接返回明确 400。
func normalizeSeedreamOpenAIImagesJSON(body []byte) ([]byte, error) {
	if existing := gjson.GetBytes(body, "image"); existing.Exists() && len(extractSeedreamInputImages(existing)) > 0 {
		return body, nil
	}
	extractCompatImageList := func(v gjson.Result) ([]string, error) {
		if !v.Exists() || v.Type == gjson.Null {
			return nil, nil
		}
		items := []gjson.Result{v}
		if v.IsArray() {
			items = v.Array()
		}
		urls := make([]string, 0, len(items))
		for _, item := range items {
			if item.Type == gjson.String {
				if u := normalizeSeedreamImageRef(item.String()); u != "" {
					urls = append(urls, u)
				}
				continue
			}
			if item.IsObject() {
				imgField := item.Get("image_url")
				var imgURL string
				if imgField.IsObject() {
					imgURL = strings.TrimSpace(imgField.Get("url").String())
				} else if imgField.Type == gjson.String {
					imgURL = strings.TrimSpace(imgField.String())
				}
				u := normalizeSeedreamImageRef(firstNonEmpty(imgURL, strings.TrimSpace(item.Get("url").String())))
				if u != "" {
					urls = append(urls, u)
					continue
				}
				if strings.TrimSpace(item.Get("file_id").String()) != "" || (imgField.IsObject() && strings.TrimSpace(imgField.Get("file_id").String()) != "") {
					return nil, errors.New("seedream does not support OpenAI file_id image references; pass image_url or data URL instead")
				}
			}
		}
		return urls, nil
	}

	var urls []string
	var sourceKeys []string
	for _, key := range []string{"images", "image_urls", "image_url"} {
		val := gjson.GetBytes(body, key)
		if !val.Exists() {
			continue
		}
		extracted, err := extractCompatImageList(val)
		if err != nil {
			return nil, err
		}
		sourceKeys = append(sourceKeys, key)
		if len(urls) == 0 && len(extracted) > 0 {
			urls = extracted
		}
	}
	if len(urls) == 0 {
		return body, nil
	}
	var imgPayload any = urls
	if len(urls) == 1 {
		imgPayload = urls[0]
	}
	updated, err := sjson.SetBytes(body, "image", imgPayload)
	if err != nil {
		return nil, err
	}
	for _, key := range sourceKeys {
		if cleaned, delErr := sjson.DeleteBytes(updated, key); delErr == nil {
			updated = cleaned
		}
	}
	return updated, nil
}

var seedreamAspectRatioPixelTable = map[string]map[string]string{
	"1:1":  {"1K": "1024x1024", "1.5K": "1536x1536", "2K": "2048x2048", "3K": "2880x2880"},
	"16:9": {"1K": "1280x720", "1.5K": "1920x1080", "2K": "2560x1440", "3K": "3840x2160"},
	"9:16": {"1K": "720x1280", "1.5K": "1080x1920", "2K": "1440x2560", "3K": "2160x3840"},
	"4:3":  {"1K": "1152x864", "1.5K": "1728x1296", "2K": "2304x1728", "3K": "3200x2400"},
	"3:4":  {"1K": "864x1152", "1.5K": "1296x1728", "2K": "1728x2304", "3K": "2400x3200"},
	"3:2":  {"1K": "1248x832", "1.5K": "1920x1280", "2K": "2496x1664", "3K": "3456x2304"},
	"2:3":  {"1K": "832x1248", "1.5K": "1280x1920", "2K": "1664x2496", "3K": "2304x3456"},
	"21:9": {"1K": "1512x648", "1.5K": "2268x972", "2K": "3024x1296", "3K": "4200x1800"},
	"2:1":  {"1K": "1440x720", "1.5K": "2048x1024", "2K": "2880x1440", "3K": "4000x2000"},
	"1:2":  {"1K": "720x1440", "1.5K": "1024x2048", "2K": "1440x2880", "3K": "2000x4000"},
}

// normalizeSeedreamAspectRatio 识别标准画幅比例（如 "16:9" 或短比值 "16x9"，双边 <= 32 以区分真实像素 WxH）。
func normalizeSeedreamAspectRatio(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if _, ok := seedreamAspectRatioPixelTable[trimmed]; ok {
		return trimmed, true
	}
	sep := ""
	switch {
	case strings.Contains(trimmed, ":"):
		sep = ":"
	case strings.Contains(strings.ToLower(trimmed), "x"):
		sep = "x"
	case strings.Contains(trimmed, "×"):
		sep = "×"
	default:
		return "", false
	}
	parts := strings.Split(strings.ToLower(trimmed), sep)
	if len(parts) != 2 {
		return "", false
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 || w > 32 || h > 32 {
		return "", false
	}
	canonical := fmt.Sprintf("%d:%d", w, h)
	_, ok := seedreamAspectRatioPixelTable[canonical]
	return canonical, ok
}

// upscaleSeedreamUnderMinPixels 将旧版 OpenAI / SD 生图工具常见的低像素尺寸（如 256x256、512x512、512x768）
// 按原宽高比等比放大到符合 Seedream 1K 下限（>= 921,600 像素）的 8 倍数尺寸。
func upscaleSeedreamUnderMinPixels(rawSize string) (string, bool) {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(rawSize)), "×", "x")
	parts := strings.Split(normalized, "x")
	if len(parts) != 2 {
		return "", false
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 32 || h <= 32 {
		return "", false
	}
	if w*16 < h || h*16 < w {
		return "", false
	}
	px := int64(w) * int64(h)
	if px <= 0 || px >= seedream55MinPixels {
		return "", false
	}
	if w == h {
		return "1024x1024", true
	}
	scale := math.Sqrt(float64(seedream55MinPixels) / float64(px))
	nw := ((int(math.Ceil(float64(w)*scale)) + 7) / 8) * 8
	nh := ((int(math.Ceil(float64(h)*scale)) + 7) / 8) * 8
	return fmt.Sprintf("%dx%d", nw, nh), true
}

// AdaptSeedreamForOpenAICompat 对通过 /v1/images/generations 与 /v1/images/edits 进入的 OpenAI 兼容请求
// 做轻量适配（原生 /api/v3/images/generations 保持 100% 透传不调用本函数）。
func AdaptSeedreamForOpenAICompat(parsed *SeedreamParsedRequest) error {
	if parsed == nil || len(parsed.JSONBody) == 0 {
		return nil
	}
	parsed.OpenAICompat = true
	body := parsed.JSONBody
	rawOutFmt := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "output_format").String()))
	switch rawOutFmt {
	case "webp":
		// OpenAI gpt-image-1 客户端常默认传 webp，自动无损转为 png（同时兼容透明背景）
		if updated, err := sjson.SetBytes(body, "output_format", "png"); err == nil {
			body = updated
		}
	case "jpg":
		if updated, err := sjson.SetBytes(body, "output_format", "jpeg"); err == nil {
			body = updated
		}
	}
	if maskVal := gjson.GetBytes(body, "mask"); maskVal.Exists() {
		if maskVal.Type == gjson.Null || (maskVal.Type == gjson.String && strings.TrimSpace(maskVal.String()) == "") {
			if updated, err := sjson.DeleteBytes(body, "mask"); err == nil {
				body = updated
			}
		} else {
			return errors.New("seedream does not support mask parameter")
		}
	}
	isLayerDecomp := gjson.GetBytes(body, "layer_decomposition").Bool()
	seqMode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "sequential_image_generation").String()))
	for _, countKey := range []string{"n", "num_images"} {
		if nVal := gjson.GetBytes(body, countKey); nVal.Exists() {
			n := 0
			switch nVal.Type {
			case gjson.Number:
				n = int(nVal.Int())
			case gjson.String:
				if parsedN, convErr := strconv.Atoi(strings.TrimSpace(nVal.String())); convErr == nil {
					n = parsedN
				}
			}
			if n > 1 && !isLayerDecomp && seqMode != "auto" {
				return fmt.Errorf("seedream does not support %s > 1 on /v1/images endpoints", countKey)
			}
			if updated, err := sjson.DeleteBytes(body, countKey); err == nil {
				body = updated
			}
		}
	}

	rawSize := strings.TrimSpace(gjson.GetBytes(body, "size").String())
	rawResolution := strings.TrimSpace(gjson.GetBytes(body, "resolution").String())
	rawAspect := strings.TrimSpace(gjson.GetBytes(body, "aspect_ratio").String())

	if isLayerDecomp {
		if rawAspect != "" {
			return errors.New("seedream layer_decomposition does not support aspect_ratio; use size auto, 1K, 1.5K, or 2K")
		}
		if _, isRatio := normalizeSeedreamAspectRatio(rawSize); isRatio {
			return errors.New("seedream layer_decomposition only supports size auto, 1K, 1.5K, or 2K (aspect ratio is not supported)")
		}
		if rawSize == "" && rawResolution != "" {
			upperRes := strings.ToUpper(rawResolution)
			switch upperRes {
			case "1K", "1.5K", "2K":
				if updated, err := sjson.SetBytes(body, "size", upperRes); err == nil {
					body = updated
					parsed.Size = upperRes
					parsed.SizeTier = NormalizeSeedreamSizeTier(upperRes)
				}
			case "AUTO":
				if updated, err := sjson.SetBytes(body, "size", "auto"); err == nil {
					body = updated
					parsed.Size = "auto"
					parsed.SizeTier = NormalizeSeedreamSizeTier("")
				}
			default:
				return fmt.Errorf("seedream layer_decomposition only supports resolution auto, 1K, 1.5K, or 2K (got %q)", rawResolution)
			}
		}
	} else {
		ratioKey, sizeIsRatio := normalizeSeedreamAspectRatio(rawSize)
		if !sizeIsRatio && rawAspect != "" {
			var ok bool
			ratioKey, ok = normalizeSeedreamAspectRatio(rawAspect)
			if !ok {
				return fmt.Errorf("unsupported seedream aspect_ratio %q (supported: 1:1, 16:9, 9:16, 4:3, 3:4, 3:2, 2:3, 21:9, 2:1, 1:2)", rawAspect)
			}
		}
		if ratioKey != "" {
			tierKey := strings.ToUpper(rawResolution)
			if tierKey == "" && !sizeIsRatio && rawSize != "" && !strings.EqualFold(rawSize, "auto") {
				tierKey = strings.ToUpper(rawSize)
			}
			if tierKey == "" || tierKey == "AUTO" {
				tierKey = "2K"
			}
			dimMap := seedreamAspectRatioPixelTable[ratioKey]
			resolvedWxH, ok := dimMap[tierKey]
			if !ok {
				return fmt.Errorf("unsupported seedream resolution %q for aspect ratio %s (supported: 1K, 1.5K, 2K, 3K)", rawResolution, ratioKey)
			}
			if updated, err := sjson.SetBytes(body, "size", resolvedWxH); err == nil {
				body = updated
				parsed.Size = resolvedWxH
				parsed.SizeTier = NormalizeSeedreamSizeTier(resolvedWxH)
			}
		} else if rawResolution != "" && (rawSize == "" || strings.EqualFold(rawSize, "auto")) {
			upperRes := strings.ToUpper(rawResolution)
			switch upperRes {
			case "1K", "1.5K", "2K":
				if updated, err := sjson.SetBytes(body, "size", upperRes); err == nil {
					body = updated
					parsed.Size = upperRes
					parsed.SizeTier = NormalizeSeedreamSizeTier(upperRes)
				}
			case "3K":
				if updated, err := sjson.SetBytes(body, "size", "2880x2880"); err == nil {
					body = updated
					parsed.Size = "2880x2880"
					parsed.SizeTier = "3K"
				}
			case "AUTO":
				if updated, err := sjson.DeleteBytes(body, "size"); err == nil {
					body = updated
					parsed.Size = ""
					parsed.SizeTier = NormalizeSeedreamSizeTier("")
				}
			default:
				return fmt.Errorf("unsupported seedream resolution %q (supported: 1K, 1.5K, 2K, 3K)", rawResolution)
			}
		} else if strings.EqualFold(rawSize, "3K") {
			if updated, err := sjson.SetBytes(body, "size", "2880x2880"); err == nil {
				body = updated
				parsed.Size = "2880x2880"
				parsed.SizeTier = "3K"
			}
		} else if strings.EqualFold(rawSize, "auto") {
			if updated, err := sjson.DeleteBytes(body, "size"); err == nil {
				body = updated
				parsed.Size = ""
				parsed.SizeTier = NormalizeSeedreamSizeTier("")
			}
		} else if strings.Contains(rawSize, ":") {
			return fmt.Errorf("unsupported seedream size aspect ratio %q (supported: 1:1, 16:9, 9:16, 4:3, 3:4, 3:2, 2:3, 21:9, 2:1, 1:2)", rawSize)
		} else if upscaled, ok := upscaleSeedreamUnderMinPixels(rawSize); ok {
			if updated, err := sjson.SetBytes(body, "size", upscaled); err == nil {
				body = updated
				parsed.Size = upscaled
				parsed.SizeTier = NormalizeSeedreamSizeTier(upscaled)
			}
		}
	}

	if userVal := strings.TrimSpace(gjson.GetBytes(body, "user").String()); userVal != "" {
		if !gjson.GetBytes(body, "safety_identifier").Exists() {
			if len(userVal) > 64 {
				userVal = userVal[:64]
			}
			if updated, err := sjson.SetBytes(body, "safety_identifier", userVal); err == nil {
				body = updated
			}
		}
		if updated, err := sjson.DeleteBytes(body, "user"); err == nil {
			body = updated
		}
	}
	for _, unsupported := range []string{
		"quality", "style", "moderation", "output_compression", "partial_images",
		"resolution", "aspect_ratio", "input_fidelity", "negative_prompt",
		"nsfw_check", "enable_safety_checker", "safety_checker", "sync_mode",
		"steps", "num_inference_steps", "cfg_scale", "sampler", "sampler_name",
		"scheduler", "stream_options",
	} {
		if gjson.GetBytes(body, unsupported).Exists() {
			if updated, err := sjson.DeleteBytes(body, unsupported); err == nil {
				body = updated
			}
		}
	}
	if parsed.Stream && isSeedream55Model(parsed.Model) {
		// 火山方舟 Seedream 5.5 上游不支持 stream=true（会报 400 InvalidParameter），
		// 在 /v1/images/* OpenAI 兼容入口自动剥离上游 stream 参数，并在响应阶段包装为标准 image_generation.completed SSE 事件。
		if updated, err := sjson.DeleteBytes(body, "stream"); err == nil {
			body = updated
		}
		parsed.CompatSSEWrap = true
	}
	parsed.JSONBody = body
	parsed.ExpectedOutput = extractSeedreamExpectedOutput(body)
	return nil
}

// ValidateSeedreamRequest 在网关同步/异步入口执行轻量无副作用的协议冲突校验，
// 提前拦截必败参数组合，避免无效异步任务进入安全审计、占用并发槽位与高额余额预留。
func ValidateSeedreamRequest(parsed *SeedreamParsedRequest) error {
	if parsed == nil || len(parsed.JSONBody) == 0 {
		return errors.New("request body is empty")
	}
	body := parsed.JSONBody
	outFmt := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "output_format").String()))
	if outFmt != "" && outFmt != "png" && outFmt != "jpeg" && outFmt != "jpg" {
		return fmt.Errorf("seedream only supports png or jpeg output_format (got %q)", outFmt)
	}
	bgVal := gjson.GetBytes(body, "background")
	bgStr := strings.ToLower(strings.TrimSpace(bgVal.String()))
	isLayerDecomp := gjson.GetBytes(body, "layer_decomposition").Bool()

	if isLayerDecomp {
		if bgVal.Exists() && bgVal.Type != gjson.Null && bgStr != "" {
			return errors.New("seedream does not accept background parameter when layer_decomposition=true")
		}
		if parsed.InputImages != 1 {
			return fmt.Errorf("seedream layer_decomposition=true requires exactly 1 input image (got %d)", parsed.InputImages)
		}
		if sz := strings.TrimSpace(gjson.GetBytes(body, "size").String()); sz != "" {
			switch strings.ToUpper(sz) {
			case "AUTO", "1K", "1.5K", "2K":
			default:
				return fmt.Errorf("seedream layer_decomposition only supports size auto, 1K, 1.5K, or 2K (got %q)", sz)
			}
		}
		if opts := gjson.GetBytes(body, "layer_decomposition_options"); opts.Exists() && opts.Type != gjson.Null {
			if !opts.IsObject() {
				return errors.New("seedream layer_decomposition_options must be a JSON object")
			}
			if maxVal := opts.Get("max_images"); maxVal.Exists() && maxVal.Type != gjson.Null {
				if maxVal.Type != gjson.Number || maxVal.Float() != float64(maxVal.Int()) || maxVal.Int() < 2 || maxVal.Int() > seedreamMaxLayerDecompositionMaxImages {
					return errors.New("seedream layer_decomposition_options.max_images must be an integer within [2, 100]")
				}
			}
			if ocrVal := opts.Get("text_recognition"); ocrVal.Exists() && ocrVal.Type != gjson.Null {
				if ocrVal.Type != gjson.True && ocrVal.Type != gjson.False {
					return errors.New("seedream layer_decomposition_options.text_recognition must be a boolean")
				}
			}
		}
		return nil
	}

	if opts := gjson.GetBytes(body, "layer_decomposition_options"); opts.Exists() && opts.Type != gjson.Null {
		return errors.New("seedream layer_decomposition_options requires layer_decomposition=true")
	}
	if bgStr != "" && bgStr != "auto" && bgStr != "transparent" && bgStr != "opaque" {
		return fmt.Errorf("seedream only supports background auto, transparent, or opaque (got %q)", bgStr)
	}
	if bgStr == "transparent" && (outFmt == "jpeg" || outFmt == "jpg") {
		return errors.New("seedream cannot combine background=transparent with output_format=jpeg; use output_format=png")
	}
	maxRefImages := seedreamMaxReferenceImagesForModel(parsed.Model, false)
	if parsed.InputImages > maxRefImages {
		return fmt.Errorf("seedream model %q supports up to %d reference images (got %d)", parsed.Model, maxRefImages, parsed.InputImages)
	}
	if strings.TrimSpace(parsed.Prompt) == "" && (parsed.InputImages == 0 || isSeedream55Model(parsed.Model)) {
		return errors.New("seedream prompt parameter is required when layer_decomposition is not enabled")
	}
	if isSeedream55Model(parsed.Model) {
		if optMode := gjson.GetBytes(body, "optimize_prompt_options.mode"); optMode.Exists() && optMode.Type != gjson.Null {
			if !strings.EqualFold(strings.TrimSpace(optMode.String()), "standard") {
				return fmt.Errorf("seedream 5.5 optimize_prompt_options.mode only supports standard (got %q)", optMode.String())
			}
		}
		if sz := strings.TrimSpace(gjson.GetBytes(body, "size").String()); sz != "" {
			upperSz := strings.ToUpper(sz)
			if upperSz != "1K" && upperSz != "1.5K" && upperSz != "2K" {
				parts := strings.Split(strings.ReplaceAll(strings.ToLower(sz), "×", "x"), "x")
				if len(parts) != 2 {
					return fmt.Errorf("seedream 5.5 size %q is invalid; pass 1K, 1.5K, 2K, or exact WxH", sz)
				}
				w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
				h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
				if errW != nil || errH != nil || w <= 0 || h <= 0 {
					return fmt.Errorf("seedream 5.5 size %q must have positive integer width and height", sz)
				}
				px := int64(w) * int64(h)
				if px < seedream55MinPixels || px > seedream55MaxPixels {
					return fmt.Errorf("seedream 5.5 size %q requires total pixels within [%d, %d] (got %d)", sz, seedream55MinPixels, seedream55MaxPixels, px)
				}
				if w*16 < h || h*16 < w {
					return fmt.Errorf("seedream 5.5 size %q requires aspect ratio within [1:16, 16:1]", sz)
				}
			}
		}
	}
	return nil
}

func isSeedreamMultipartImageField(name string) bool {
	switch name {
	case "image", "image[]", "images", "images[]", "image_url", "image_urls", "image_urls[]":
		return true
	}
	return (strings.HasPrefix(name, "image[") ||
		strings.HasPrefix(name, "images[") ||
		strings.HasPrefix(name, "image_urls[")) && strings.HasSuffix(name, "]")
}

func normalizeSeedreamImageMIME(rawHeader, filename string, data []byte) string {
	if raw := strings.TrimSpace(rawHeader); raw != "" {
		if mt, _, err := mime.ParseMediaType(raw); err == nil {
			mt = strings.ToLower(strings.TrimSpace(mt))
			if mt == "image/jpg" {
				return "image/jpeg"
			}
			if strings.HasPrefix(mt, "image/") {
				return mt
			}
		}
	}
	if detected := strings.ToLower(strings.TrimSpace(detectedImageContentType(data))); detected != "" {
		if detected == "image/jpg" {
			return "image/jpeg"
		}
		return detected
	}
	if len(data) >= 12 {
		if string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
			return "image/webp"
		}
		if (data[0] == 'I' && data[1] == 'I' && data[2] == 42 && data[3] == 0) ||
			(data[0] == 'M' && data[1] == 'M' && data[2] == 0 && data[3] == 42) {
			return "image/tiff"
		}
		if string(data[4:8]) == "ftyp" {
			brand := strings.ToLower(string(data[8:12]))
			if strings.HasPrefix(brand, "hei") || strings.HasPrefix(brand, "mif") {
				return "image/heic"
			}
		}
	}
	if dot := strings.LastIndexByte(filename, '.'); dot >= 0 && dot+1 < len(filename) {
		switch strings.ToLower(strings.TrimSpace(filename[dot+1:])) {
		case "jpg", "jpeg":
			return "image/jpeg"
		case "png":
			return "image/png"
		case "webp":
			return "image/webp"
		case "bmp":
			return "image/bmp"
		case "gif":
			return "image/gif"
		case "tif", "tiff":
			return "image/tiff"
		case "heic":
			return "image/heic"
		case "heif":
			return "image/heif"
		}
	}
	return "image/png"
}

func parseSeedreamMultipartRequest(boundary string, body []byte) (*SeedreamParsedRequest, error) {
	if strings.TrimSpace(boundary) == "" {
		return nil, errors.New("multipart boundary is missing")
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	// 默认关闭水印，仅当表单显式传入 watermark=true 时才开启
	payload := map[string]any{"watermark": false}
	var imageDataURLs []string
	var model, prompt, size, responseFormat string
	expectedOutput := 1
	partCount := 0
	var totalImageBytes int64

	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse multipart form: %w", err)
		}
		partCount++
		if partCount > seedreamMaxMultipartParts {
			_ = part.Close()
			return nil, fmt.Errorf("multipart form exceeds %d parts", seedreamMaxMultipartParts)
		}
		name := strings.TrimSpace(part.FormName())
		filename := strings.TrimSpace(part.FileName())

		if name == "mask" || name == "markup" {
			maskBytes, _ := io.ReadAll(io.LimitReader(part, 64))
			_ = part.Close()
			if len(bytes.TrimSpace(maskBytes)) == 0 {
				continue
			}
			return nil, fmt.Errorf("seedream does not support %s parameter", name)
		}

		if isSeedreamMultipartImageField(name) {
			data, readErr := io.ReadAll(io.LimitReader(part, seedreamMaxMultipartFile+1))
			_ = part.Close()
			if readErr != nil {
				return nil, fmt.Errorf("read multipart image: %w", readErr)
			}
			if int64(len(data)) > seedreamMaxMultipartFile {
				return nil, fmt.Errorf("uploaded image exceeds %d bytes", seedreamMaxMultipartFile)
			}
			totalImageBytes += int64(len(data))
			if totalImageBytes > seedreamMaxMultipartTotalBytes {
				return nil, fmt.Errorf("total uploaded reference images exceed %d bytes", seedreamMaxMultipartTotalBytes)
			}
			if len(imageDataURLs) >= seedreamMaxMultipartImages {
				return nil, fmt.Errorf("too many reference images (max %d)", seedreamMaxMultipartImages)
			}
			if model != "" {
				isDecomp, _ := payload["layer_decomposition"].(bool)
				earlyMax := seedreamMaxReferenceImagesForModel(model, isDecomp)
				if len(imageDataURLs) >= earlyMax {
					return nil, fmt.Errorf("too many reference images (max %d)", earlyMax)
				}
			}
			if filename == "" {
				// 表单字段传的可能是 URL、Data URL 或纯 Base64
				if val := normalizeSeedreamImageRef(string(data)); val != "" {
					imageDataURLs = append(imageDataURLs, val)
				}
				continue
			}
			if len(data) == 0 {
				continue
			}
			ct := normalizeSeedreamImageMIME(part.Header.Get("Content-Type"), filename, data)
			prefix := "data:" + ct + ";base64,"
			var sb strings.Builder
			sb.Grow(len(prefix) + base64.StdEncoding.EncodedLen(len(data)))
			_, _ = sb.WriteString(prefix)
			enc := base64.NewEncoder(base64.StdEncoding, &sb)
			_, _ = enc.Write(data)
			_ = enc.Close()
			imageDataURLs = append(imageDataURLs, sb.String())
			continue
		}
		if filename != "" {
			_ = part.Close()
			return nil, fmt.Errorf("unsupported multipart file field %q", name)
		}

		valBytes, readErr := io.ReadAll(io.LimitReader(part, 1<<20))
		_ = part.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read multipart field %q: %w", name, readErr)
		}
		val := strings.TrimSpace(string(valBytes))
		if name == "" || val == "" {
			continue
		}
		switch name {
		case "model":
			model = val
			payload["model"] = val
		case "prompt":
			prompt = val
			payload["prompt"] = val
		case "size":
			size = val
			payload["size"] = val
		case "response_format":
			switch strings.ToLower(val) {
			case "b64_json", "b64", "base64":
				responseFormat = "b64_json"
			default:
				responseFormat = "url"
			}
			payload["response_format"] = responseFormat
		case "n":
			if n, convErr := strconv.Atoi(val); convErr == nil && n > 0 {
				expectedOutput = n
				payload["n"] = n
			}
		case "watermark", "stream", "layer_decomposition":
			if b, convErr := strconv.ParseBool(val); convErr == nil {
				payload[name] = b
			}
		default:
			payload[name] = decodeSeedreamMultipartFieldValue(name, val)
		}
	}

	if model == "" {
		return nil, errors.New("model is required")
	}
	isDecompFinal, _ := payload["layer_decomposition"].(bool)
	if maxAllowed := seedreamMaxReferenceImagesForModel(model, isDecompFinal); len(imageDataURLs) > maxAllowed {
		return nil, fmt.Errorf("too many reference images (max %d)", maxAllowed)
	}
	if len(imageDataURLs) == 1 {
		payload["image"] = imageDataURLs[0]
	} else if len(imageDataURLs) > 1 {
		payload["image"] = imageDataURLs
	}
	if responseFormat == "" {
		responseFormat = "url"
	}
	jsonBody, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode seedream JSON payload: %w", err)
	}
	inputImageList := collectSeedreamInputImages(jsonBody)
	if parsedExpected := extractSeedreamExpectedOutput(jsonBody); parsedExpected > expectedOutput {
		expectedOutput = parsedExpected
	}
	return &SeedreamParsedRequest{
		Model:          model,
		Prompt:         prompt,
		Size:           size,
		SizeTier:       NormalizeSeedreamSizeTier(size),
		InputImages:    len(inputImageList),
		ExpectedOutput: expectedOutput,
		ResponseFormat: responseFormat,
		Stream:         gjson.GetBytes(jsonBody, "stream").Bool(),
		Multipart:      true,
		JSONBody:       jsonBody,
		ModerationBody: buildSeedreamModerationBody(model, prompt, inputImageList),
	}, nil
}

const (
	seedreamDefaultLayerDecompositionMaxImages = 30
	seedreamMaxLayerDecompositionMaxImages     = 100
	seedreamDefaultSequentialMaxImages         = 15
)

func extractSeedreamExpectedOutput(body []byte) int {
	expectedOutput := int(gjson.GetBytes(body, "n").Int())

	// Seedream 5.5 图层拆分模式（layer_decomposition=true）：
	// 官方默认最多输出 30 张（含底图），显式配置 max_images 最高可达 100 张。
	if gjson.GetBytes(body, "layer_decomposition").Bool() {
		layerMax := int(gjson.GetBytes(body, "layer_decomposition_options.max_images").Int())
		if layerMax <= 0 {
			layerMax = int(gjson.GetBytes(body, "layer_decomposition_options.max_layers").Int())
		}
		if layerMax <= 0 {
			layerMax = seedreamDefaultLayerDecompositionMaxImages
		}
		if layerMax > seedreamMaxLayerDecompositionMaxImages {
			layerMax = seedreamMaxLayerDecompositionMaxImages
		}
		if layerMax > expectedOutput {
			expectedOutput = layerMax
		}
	}

	// 组图模式（sequential_image_generation）：未显式 disabled 时读取 max_images；
	// 设为 auto 且省略 max_images 时按官方最大输出上限 15 张预留，防止低余额并发透支。
	seqMode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "sequential_image_generation").String()))
	if seqMode != "disabled" {
		maxSeq := int(gjson.GetBytes(body, "sequential_image_generation_options.max_images").Int())
		if maxSeq <= 0 && seqMode == "auto" {
			maxSeq = seedreamDefaultSequentialMaxImages
		}
		if maxSeq > expectedOutput {
			expectedOutput = maxSeq
		}
	}

	if expectedOutput <= 0 {
		expectedOutput = 1
	}
	return expectedOutput
}

func decodeSeedreamMultipartFieldValue(name, val string) any {
	// 对结构化 JSON 对象/数组（如 sequential_image_generation_options、tools、optimize_prompt_options）
	// 还原为原生 JSON 值，避免 json.Marshal 时二次编码为字符串导致上游参数类型错误。
	if (strings.HasPrefix(val, "{") && strings.HasSuffix(val, "}")) ||
		(strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]")) {
		raw := []byte(val)
		if json.Valid(raw) {
			return json.RawMessage(raw)
		}
	}
	switch name {
	case "seed":
		if n, err := strconv.ParseInt(val, 10, 64); err == nil {
			return n
		}
	case "guidance_scale":
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			return f
		}
	}
	return val
}

func extractSeedreamInputImages(v gjson.Result) []string {
	if !v.Exists() || v.Type == gjson.Null {
		return nil
	}
	if v.IsArray() {
		out := make([]string, 0, len(v.Array()))
		for _, item := range v.Array() {
			if s := strings.TrimSpace(item.String()); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	if s := strings.TrimSpace(v.String()); s != "" {
		return []string{s}
	}
	return nil
}

func collectSeedreamInputImages(jsonBody []byte) []string {
	images := extractSeedreamInputImages(gjson.GetBytes(jsonBody, "image"))
	if extra := gjson.GetBytes(jsonBody, "additional_images"); extra.Exists() {
		images = append(images, extractSeedreamInputImages(extra)...)
	}
	return images
}

func buildSeedreamModerationBody(model, prompt string, imageURLs []string) []byte {
	payload := map[string]any{}
	if trimmed := strings.TrimSpace(prompt); trimmed != "" {
		payload["prompt"] = trimmed
	}
	if len(imageURLs) > 0 {
		images := make([]map[string]string, 0, len(imageURLs))
		for _, raw := range imageURLs {
			if u := strings.TrimSpace(raw); u != "" {
				images = append(images, map[string]string{"image_url": u})
			}
		}
		if len(images) > 0 {
			payload["images"] = images
		}
	}
	if len(payload) == 0 {
		return nil
	}
	if trimmedModel := strings.TrimSpace(model); trimmedModel != "" {
		payload["model"] = trimmedModel
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return b
}

// NormalizeSeedreamSizeTier 将 Seedream 的 size 字符串（如 "1K", "1.5K", "2K", "3K", "4K" 或 "2496x1664"）
// 归一化为渠道定价分层标签，像素分界严格对齐火山方舟官方价格表：
//   - P <= 1.40M -> 1K；1.40M < P <= 2.61M -> 1.5K（同属官方 <=2.61M 档）
//   - 2.61M < P <= 4.63M -> 2K（官方 2.61M~4.63M 档）
//   - 4.63M < P <= 8.30M -> 3K（官方 4.63M~8.30M 档）
//   - P > 8.30M -> 4K
func NormalizeSeedreamSizeTier(size string) string {
	trimmed := strings.TrimSpace(strings.ToUpper(size))
	if trimmed == "" {
		return "2K"
	}
	switch trimmed {
	case "1K", "1.5K", "2K", "3K", "4K":
		return trimmed
	}
	if px := int64(ParseImageSizePixels(trimmed)); px > 0 {
		switch {
		case px <= SeedreamPixels1KMax:
			return "1K"
		case px <= SeedreamPixels1_5KMax:
			return "1.5K"
		case px <= SeedreamPixels2KMax:
			return "2K"
		case px <= SeedreamPixels3KMax:
			return "3K"
		default:
			return "4K"
		}
	}
	return NormalizeImageBillingTierOrDefault(trimmed)
}

func seedreamTierRank(tier string) int {
	switch strings.ToUpper(strings.TrimSpace(tier)) {
	case "1K":
		return 1
	case "1.5K":
		return 2
	case "2K":
		return 3
	case "3K":
		return 4
	case "4K":
		return 5
	default:
		return 0
	}
}

// ApplySeedreamImageBillingResolution 使用 Seedream 的总像素分档口径解析图片计费元数据，
// 避免 OpenAI 通用的 maxEdge 规则把 2496x1664 等 2K 宽图误判为 4K。
func ApplySeedreamImageBillingResolution(result *OpenAIForwardResult) {
	if result == nil || result.ImageCount <= 0 {
		return
	}
	outputSizes := compactTrimmedStrings(result.ImageOutputSizes)
	if len(outputSizes) == 0 && strings.TrimSpace(result.ImageOutputSize) != "" {
		outputSizes = []string{strings.TrimSpace(result.ImageOutputSize)}
	}
	if len(outputSizes) > 0 {
		breakdown := make(map[string]int)
		highestTier := ""
		for _, sz := range outputSizes {
			tier := NormalizeSeedreamSizeTier(sz)
			breakdown[tier]++
			if seedreamTierRank(tier) > seedreamTierRank(highestTier) {
				highestTier = tier
			}
		}
		result.ImageOutputSizes = outputSizes
		if result.ImageOutputSize == "" {
			result.ImageOutputSize = outputSizes[0]
		}
		if highestTier != "" {
			result.ImageSize = highestTier
		}
		result.ImageSizeSource = ImageSizeSourceOutput
		result.ImageSizeBreakdown = breakdown
		return
	}
	if trimmed := strings.TrimSpace(result.ImageSize); trimmed != "" {
		result.ImageSize = NormalizeSeedreamSizeTier(trimmed)
		if result.ImageSizeSource == "" {
			result.ImageSizeSource = ImageSizeSourceInput
		}
		return
	}
	result.ImageSize = "2K"
	result.ImageSizeSource = ImageSizeSourceDefault
}

func buildSeedreamImagesURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = DefaultSeedreamBaseURL
	}
	if strings.HasSuffix(base, "/images/generations") {
		return base
	}
	if strings.HasSuffix(base, "/api/v3") || strings.HasSuffix(base, "/v3") || strings.HasSuffix(base, "/v1") {
		return base + "/images/generations"
	}
	return base + "/api/v3/images/generations"
}

// ParseSeedreamURLExpiry 解析火山方舟 TOS 预签名 URL 中的 X-Tos-Date + X-Tos-Expires（大小写不敏感，带溢出与年份边界保护），
// 缺失时按 fallbackStart + 24h 计算。
func ParseSeedreamURLExpiry(rawURL string, fallbackStart time.Time) *time.Time {
	if fallbackStart.IsZero() {
		fallbackStart = time.Now().UTC()
	}
	if parsed, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		if exp := parseSignedDurationExpiry(parsed.Query(), "X-Tos-Date", "X-Tos-Expires", fallbackStart); exp != nil {
			return exp
		}
	}
	return clampJSONSafeTimePtr(fallbackStart.Add(seedreamDefaultURLExpiry).UTC())
}

// SeedreamUpstreamError 封装火山方舟非 2xx 响应，延后到 handler 判定是否换号重试，
// 避免在 ForwardSeedream 内过早写入响应导致多账号故障切换永远无法触发。
type SeedreamUpstreamError struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	Retryable  bool
}

func (e *SeedreamUpstreamError) Error() string {
	if e == nil {
		return "seedream upstream error"
	}
	return fmt.Sprintf("seedream upstream status %d", e.StatusCode)
}

func isSeedreamRetryableStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusUnauthorized,
		http.StatusPaymentRequired,
		http.StatusForbidden,
		http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		529:
		return true
	default:
		return statusCode >= http.StatusInternalServerError
	}
}

func shouldApplySeedreamAccountSideEffects(statusCode int, respBody []byte) bool {
	if statusCode == http.StatusForbidden {
		return isSeedreamAccountLevel403(respBody)
	}
	return true
}

// isSeedreamAccountLevel403 仅对明确属于火山方舟账号级停服/欠费/凭据禁用的 403 返回 true。
// 对资源/模型/Endpoint 级 403（如 AccessDenied）及 HTML 拦截页返回 false，避免换号重放把健康账号池连锁永久禁用。
func isSeedreamAccountLevel403(respBody []byte) bool {
	if len(respBody) == 0 || isHTMLResponse(respBody) || !gjson.ValidBytes(respBody) {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		gjson.GetBytes(respBody, "error.code").String(),
		gjson.GetBytes(respBody, "code").String(),
		gjson.GetBytes(respBody, "ResponseMetadata.Error.Code").String(),
	)))
	switch {
	case strings.Contains(code, "overdue"),
		strings.Contains(code, "arrear"),
		strings.Contains(code, "accountsuspended"),
		strings.Contains(code, "account_suspended"),
		strings.Contains(code, "accountdisabled"),
		strings.Contains(code, "account_disabled"),
		strings.Contains(code, "accountfrozen"),
		strings.Contains(code, "account_frozen"),
		strings.Contains(code, "accountbanned"),
		strings.Contains(code, "account_banned"),
		strings.Contains(code, "usersuspended"),
		strings.Contains(code, "user_suspended"),
		strings.Contains(code, "apikeydisabled"),
		strings.Contains(code, "api_key_disabled"),
		strings.Contains(code, "apikeyrevoked"),
		strings.Contains(code, "api_key_revoked"),
		strings.Contains(code, "apikeyexpired"),
		strings.Contains(code, "api_key_expired"),
		strings.Contains(code, "invalidapikey"),
		strings.Contains(code, "invalid_api_key"),
		strings.Contains(code, "insufficientbalance"),
		strings.Contains(code, "insufficient_balance"):
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		gjson.GetBytes(respBody, "error.message").String(),
		gjson.GetBytes(respBody, "message").String(),
		gjson.GetBytes(respBody, "ResponseMetadata.Error.Message").String(),
	)))
	for _, token := range []string{
		"account overdue",
		"account has an overdue",
		"account is overdue",
		"overdue balance",
		"account is suspended",
		"account has been suspended",
		"account is disabled",
		"account has been disabled",
		"api key is disabled",
		"api key has been disabled",
		"api key has been revoked",
		"欠费",
		"账户已停服",
		"账号已停用",
	} {
		if strings.Contains(msg, token) {
			return true
		}
	}
	return false
}

// WriteSeedreamUpstreamError 将最终未恢复的 Seedream 上游错误响应原样透传给客户端。
func (s *OpenAIGatewayService) WriteSeedreamUpstreamError(c *gin.Context, upstreamErr *SeedreamUpstreamError) {
	if c == nil || upstreamErr == nil {
		return
	}
	writeGrokMediaResponse(c, &http.Response{
		StatusCode: upstreamErr.StatusCode,
		Header:     upstreamErr.Header,
	}, upstreamErr.Body, s.responseHeaderFilter)
}

// SelectAccountWithSchedulerForSeedream 仅在 PlatformSeedream 账号池内 O(1) 调度，
// 不经过 OpenAI 兼容平台的 NormalizeOpenAICompatiblePlatform / IsOpenAICompatible 过滤，
// 保证媒体平台严格隔离、绝不扫描文本账号。
func (s *OpenAIGatewayService) SelectAccountWithSchedulerForSeedream(
	ctx context.Context,
	groupID *int64,
	_ string,
	requestedModel string,
	excludedIDs map[int64]struct{},
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	decision := OpenAIAccountScheduleDecision{Layer: openAIAccountScheduleLayerLoadBalance}
	mapping, routingModel, restricted := resolveChannelRoutingModel(ctx, s.channelService, groupID, requestedModel)
	if !mapping.Mapped {
		if canonicalReq := ResolveSeedreamModelAlias(requestedModel); canonicalReq != requestedModel {
			canonMapping, canonRouting, canonRestricted := resolveChannelRoutingModel(ctx, s.channelService, groupID, canonicalReq)
			if canonMapping.Mapped {
				mapping, routingModel, restricted = canonMapping, canonRouting, canonRestricted
			} else if restricted && !canonRestricted {
				restricted = false
			}
		}
	}
	if restricted {
		return nil, decision, fmt.Errorf("%w supporting model: %s (channel pricing restriction)", ErrNoAvailableAccounts, requestedModel)
	}
	if strings.TrimSpace(routingModel) == "" {
		routingModel = requestedModel
	}
	canonicalRoutingModel := ResolveSeedreamModelAlias(routingModel)
	needsUpstreamCheck := s.needsUpstreamChannelRestrictionCheck(ctx, groupID)

	var (
		accounts []Account
		err      error
	)
	if s.schedulerSnapshot != nil {
		accounts, _, err = s.schedulerSnapshot.ListSchedulableAccounts(ctx, groupID, PlatformSeedream, false)
	} else if s.accountRepo != nil {
		if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple {
			accounts, err = s.accountRepo.ListSchedulableByPlatform(ctx, PlatformSeedream)
		} else if groupID != nil {
			accounts, err = s.accountRepo.ListSchedulableByGroupIDAndPlatform(ctx, *groupID, PlatformSeedream)
		} else {
			accounts, err = s.accountRepo.ListSchedulableUngroupedByPlatform(ctx, PlatformSeedream)
		}
	} else {
		return nil, decision, fmt.Errorf("%w: no Seedream account repository configured", ErrNoAvailableAccounts)
	}
	if err != nil {
		return nil, decision, fmt.Errorf("query seedream accounts failed: %w", err)
	}

	candidates := make([]*Account, 0, len(accounts))
	for i := range accounts {
		acc := &accounts[i]
		if acc.Platform != PlatformSeedream {
			continue
		}
		if _, excluded := excludedIDs[acc.ID]; excluded {
			continue
		}
		if s.isOpenAIAccountRuntimeBlocked(acc) {
			continue
		}
		if routingModel != "" {
			checkModel := routingModel
			if !acc.IsModelSupported(checkModel) && canonicalRoutingModel != checkModel && acc.IsModelSupported(canonicalRoutingModel) {
				checkModel = canonicalRoutingModel
			}
			if !acc.IsSchedulableForModelWithContext(ctx, checkModel) {
				continue
			}
			upstreamModel := resolveSeedreamAccountUpstreamModel(acc, routingModel)
			if upstreamModel != "" && upstreamModel != checkModel && acc.isRateLimitActiveForKey(upstreamModel) {
				continue
			}
			if !acc.IsModelSupported(checkModel) {
				continue
			}
			if needsUpstreamCheck && groupID != nil && s.isUpstreamModelRestrictedByChannel(ctx, *groupID, acc, checkModel, false) {
				if acc.GetMappedModel(checkModel) != checkModel || canonicalRoutingModel == checkModel ||
					s.isUpstreamModelRestrictedByChannel(ctx, *groupID, acc, canonicalRoutingModel, false) {
					continue
				}
			}
		} else if !acc.IsSchedulable() {
			continue
		}
		candidates = append(candidates, acc)
	}
	if len(candidates) == 0 {
		return nil, decision, fmt.Errorf("%w: no available Seedream accounts supporting model: %s", ErrNoAvailableAccounts, routingModel)
	}

	loadMap := map[int64]*AccountLoadInfo{}
	if s.concurrencyService != nil {
		loadReq := make([]AccountWithConcurrency, 0, len(candidates))
		for _, acc := range candidates {
			loadReq = append(loadReq, AccountWithConcurrency{
				ID:             acc.ID,
				MaxConcurrency: acc.EffectiveLoadFactor(),
			})
		}
		if batchLoad, loadErr := s.concurrencyService.GetAccountsLoadBatch(ctx, loadReq); loadErr == nil && batchLoad != nil {
			loadMap = batchLoad
		}
	}

	accountLoadRate := func(acc *Account) int {
		if info := loadMap[acc.ID]; info != nil {
			return info.LoadRate
		}
		return 0
	}
	accountSaturated := func(acc *Account) bool {
		if acc.Concurrency <= 0 {
			return false
		}
		if info := loadMap[acc.ID]; info != nil {
			return info.LoadRate >= 100
		}
		return false
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		satA, satB := accountSaturated(a), accountSaturated(b)
		if satA != satB {
			return !satA
		}
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		lrA, lrB := accountLoadRate(a), accountLoadRate(b)
		if lrA != lrB {
			return lrA < lrB
		}
		if a.LastUsedAt == nil && b.LastUsedAt != nil {
			return true
		}
		if a.LastUsedAt != nil && b.LastUsedAt == nil {
			return false
		}
		if a.LastUsedAt != nil && b.LastUsedAt != nil && !a.LastUsedAt.Equal(*b.LastUsedAt) {
			return a.LastUsedAt.Before(*b.LastUsedAt)
		}
		return a.ID < b.ID
	})

	for _, acc := range candidates {
		acq, acqErr := s.tryAcquireAccountSlot(ctx, acc.ID, acc.Concurrency)
		if acqErr == nil && acq != nil && acq.Acquired {
			sel, selErr := s.newSelectionResult(ctx, acc, true, acq.ReleaseFunc, nil)
			if selErr != nil {
				if acq.ReleaseFunc != nil {
					acq.ReleaseFunc()
				}
				return nil, decision, selErr
			}
			decision.SelectedAccountID = sel.Account.ID
			decision.SelectedAccountType = sel.Account.Type
			return sel, decision, nil
		}
	}

	waitTimeout := 30 * time.Second
	if s.cfg != nil && s.cfg.Gateway.Scheduling.FallbackWaitTimeout > 0 {
		waitTimeout = s.cfg.Gateway.Scheduling.FallbackWaitTimeout
	}
	resolveMaxWaiting := func(acc *Account) int {
		if s.cfg != nil && s.cfg.Gateway.Scheduling.FallbackMaxWaiting > 0 {
			return s.cfg.Gateway.Scheduling.FallbackMaxWaiting
		}
		return max(1, acc.Concurrency)
	}
	fallback := candidates[0]
	maxWaiting := resolveMaxWaiting(fallback)
	// 满并发降级时按各账号当前等待队列计数挑出未满且排队最少的账号，避免全部集中到 candidates[0] 触发惊群 429。
	if s.concurrencyService != nil && len(candidates) > 1 {
		bestWaiting := -1
		for _, acc := range candidates {
			mw := resolveMaxWaiting(acc)
			waiting, wErr := s.concurrencyService.GetAccountWaitingCount(ctx, acc.ID)
			if wErr != nil {
				continue
			}
			if waiting >= mw {
				continue
			}
			if bestWaiting < 0 || waiting < bestWaiting {
				bestWaiting = waiting
				fallback = acc
				maxWaiting = mw
			}
		}
	}
	sel, selErr := s.newSelectionResult(ctx, fallback, false, nil, &AccountWaitPlan{
		AccountID:      fallback.ID,
		MaxConcurrency: fallback.Concurrency,
		Timeout:        waitTimeout,
		MaxWaiting:     maxWaiting,
	})
	if selErr != nil {
		return nil, decision, selErr
	}
	decision.SelectedAccountID = sel.Account.ID
	decision.SelectedAccountType = sel.Account.Type
	return sel, decision, nil
}

func resolveSeedreamAccountUpstreamModel(account *Account, effectiveModel string) string {
	if account == nil {
		return ResolveSeedreamModelAlias(effectiveModel)
	}
	upstreamModel := strings.TrimSpace(account.GetMappedModel(effectiveModel))
	if upstreamModel == "" {
		upstreamModel = effectiveModel
	}
	if upstreamModel == effectiveModel {
		if canonical := ResolveSeedreamModelAlias(effectiveModel); canonical != effectiveModel {
			if mappedCanonical := strings.TrimSpace(account.GetMappedModel(canonical)); mappedCanonical != "" {
				upstreamModel = mappedCanonical
			} else {
				upstreamModel = canonical
			}
		}
	}
	return upstreamModel
}

// ForwardSeedream 1:1 透传 Seedream 5.5 全部官方参数至火山方舟 /api/v3/images/generations，
// 支持非流式 JSON 与流式 SSE 旁路提取，并精确解析 usage.input_images、usage.generated_images 与官方 URL 过期时间。
func (s *OpenAIGatewayService) ForwardSeedream(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	parsed *SeedreamParsedRequest,
	channelMappedModel string,
) (*OpenAIForwardResult, error) {
	if account == nil || account.Platform != PlatformSeedream {
		return nil, fmt.Errorf("seedream requires a seedream platform account")
	}
	token := strings.TrimSpace(account.GetCredential("api_key"))
	if token == "" {
		return nil, fmt.Errorf("seedream account missing api_key")
	}
	rawBase := strings.TrimSpace(account.GetCredential("base_url"))
	if rawBase == "" {
		rawBase = DefaultSeedreamBaseURL
	}
	validatedBase, err := s.validateUpstreamBaseURL(rawBase)
	if err != nil {
		return nil, err
	}
	targetURL := buildSeedreamImagesURL(validatedBase)

	effectiveModel := parsed.Model
	if strings.TrimSpace(channelMappedModel) != "" {
		effectiveModel = strings.TrimSpace(channelMappedModel)
	}
	upstreamModel := resolveSeedreamAccountUpstreamModel(account, effectiveModel)

	forwardBody := parsed.JSONBody
	if upstreamModel != parsed.Model {
		rewritten, setErr := sjson.SetBytes(forwardBody, "model", upstreamModel)
		if setErr == nil {
			forwardBody = rewritten
		}
	}
	compatSSEWrap := parsed.CompatSSEWrap
	if parsed.OpenAICompat && parsed.Stream && isSeedream55Model(upstreamModel) {
		compatSSEWrap = true
		if gjson.GetBytes(forwardBody, "stream").Exists() {
			if cleaned, delErr := sjson.DeleteBytes(forwardBody, "stream"); delErr == nil {
				forwardBody = cleaned
			}
		}
	}

	// 生图是长耗时、上游侧已产生实际成本的操作：客户端超时或中途断开不应取消已发出的上游请求，
	// 复用与 OpenAI 生图一致的有界脱钩上下文（由传输层 NewUpstreamAttemptContext 施加 drain 上限），
	// 确保继续读取上游结果并完成记账与创作记录落库。
	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx, s.openAIImageDrainTimeout())
	defer releaseUpstreamCtx()

	started := time.Now()
	req, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(forwardBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if parsed.Stream && !compatSSEWrap {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	account.ApplyHeaderOverrides(req.Context(), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, nil)
	SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(started).Milliseconds())
	if err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(upstreamCtx, c, account, err, true)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 {
		respBody, readErr := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
		if readErr != nil {
			return nil, readErr
		}
		retryable := isSeedreamRetryableStatus(resp.StatusCode)
		if resp.StatusCode >= 400 && retryable && shouldApplySeedreamAccountSideEffects(resp.StatusCode, respBody) {
			s.handleFailoverSideEffects(upstreamCtx, resp, account, respBody, upstreamModel)
		}
		return nil, &SeedreamUpstreamError{
			StatusCode: resp.StatusCode,
			Header:     resp.Header.Clone(),
			Body:       respBody,
			Retryable:  retryable,
		}
	}

	respContentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if strings.Contains(respContentType, "text/event-stream") {
		return s.forwardSeedreamSSE(c, resp, resp.Body, parsed, upstreamModel, started)
	}

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}
	if parsed.Stream && looksLikeSeedreamSSEBody(respBody) {
		return s.forwardSeedreamSSE(c, resp, bytes.NewReader(respBody), parsed, upstreamModel, started)
	}
	if compatSSEWrap {
		s.writeSeedreamCompatSSE(c, resp, respBody)
	} else if c != nil && c.Writer != nil && c.Writer.Written() {
		// 排队期间已发过 SSE 心跳但上游最终返回 JSON 时，以标准 SSE 数据帧包装输出，避免往 SSE 流裸写 JSON。
		_, _ = c.Writer.Write([]byte("data: "))
		_, _ = c.Writer.Write(respBody)
		_, _ = c.Writer.Write([]byte("\n\ndata: [DONE]\n\n"))
		if flusher, ok := c.Writer.(http.Flusher); ok {
			flusher.Flush()
		}
	} else {
		writeGrokMediaResponse(c, resp, respBody, s.responseHeaderFilter)
	}

	return parseSeedreamForwardResult(respBody, resp.Header, parsed, upstreamModel, time.Since(started)), nil
}

// writeSeedreamCompatSSE 将火山方舟非流式 JSON 响应包装为 OpenAI Images 标准流式 SSE 事件（image_generation.completed），
// 兼容 /docs/api-scripts、生图 skill 脚本与 OpenAI SDK 在 stream=true 下的解析约定。
func (s *OpenAIGatewayService) writeSeedreamCompatSSE(c *gin.Context, resp *http.Response, respBody []byte) {
	if c == nil || c.Writer == nil || resp == nil {
		return
	}
	if !c.Writer.Written() {
		writeOpenAIPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
		for _, hopHeader := range []string{"Content-Length", "Transfer-Encoding", "Content-Encoding", "Connection", "Keep-Alive", "Set-Cookie"} {
			c.Writer.Header().Del(hopHeader)
		}
		c.Writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("X-Accel-Buffering", "no")
		c.Writer.WriteHeader(resp.StatusCode)
	}
	eventName, payload := buildSeedreamCompatSSEPayload(respBody)
	_, _ = fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\ndata: [DONE]\n\n", eventName, payload)
	if flusher, ok := c.Writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

func buildSeedreamCompatSSEPayload(respBody []byte) (string, []byte) {
	if !gjson.ValidBytes(respBody) {
		return "error", []byte(`{"type":"error","error":{"type":"upstream_error","message":"invalid Seedream JSON response"}}`)
	}
	var firstValid gjson.Result
	var firstErr gjson.Result
	for _, item := range gjson.GetBytes(respBody, "data").Array() {
		b64 := strings.TrimSpace(item.Get("b64_json").String())
		rawURL := strings.TrimSpace(item.Get("url").String())
		if b64 != "" || isDirectUpstreamHTTPURL(rawURL) {
			firstValid = item
			break
		}
		if !firstErr.Exists() && item.Get("error").Exists() {
			firstErr = item.Get("error")
		}
	}
	if !firstValid.Exists() {
		errPayload := []byte(`{"type":"error","error":{"type":"upstream_error","message":"Seedream returned no image output"}}`)
		if msg := strings.TrimSpace(firstErr.Get("message").String()); msg != "" {
			if updated, err := sjson.SetBytes(errPayload, "error.message", msg); err == nil {
				errPayload = updated
			}
		}
		if code := strings.TrimSpace(firstErr.Get("code").String()); code != "" {
			if updated, err := sjson.SetBytes(errPayload, "error.code", code); err == nil {
				errPayload = updated
			}
		}
		return "error", errPayload
	}

	payload := append([]byte(nil), respBody...)
	createdUnix := gjson.GetBytes(payload, "created").Int()
	if createdUnix <= 0 {
		createdUnix = time.Now().Unix()
	}
	if updated, err := sjson.SetBytes(payload, "type", "image_generation.completed"); err == nil {
		payload = updated
	}
	if !gjson.GetBytes(payload, "created_at").Exists() {
		if updated, err := sjson.SetBytes(payload, "created_at", createdUnix); err == nil {
			payload = updated
		}
	}
	for _, key := range []string{"b64_json", "url", "size", "output_format", "background"} {
		if gjson.GetBytes(payload, key).Exists() {
			continue
		}
		if val := strings.TrimSpace(firstValid.Get(key).String()); val != "" {
			if updated, err := sjson.SetBytes(payload, key, val); err == nil {
				payload = updated
			}
		}
	}
	var compact bytes.Buffer
	if json.Compact(&compact, payload) == nil {
		payload = compact.Bytes()
	}
	return "image_generation.completed", payload
}

func looksLikeSeedreamSSEBody(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return bytes.HasPrefix(trimmed, []byte("data:")) ||
		bytes.HasPrefix(trimmed, []byte("event:")) ||
		bytes.HasPrefix(trimmed, []byte(":"))
}

func (s *OpenAIGatewayService) forwardSeedreamSSE(
	c *gin.Context,
	resp *http.Response,
	bodyReader io.Reader,
	parsed *SeedreamParsedRequest,
	upstreamModel string,
	started time.Time,
) (*OpenAIForwardResult, error) {
	if c != nil && c.Writer != nil && !c.Writer.Written() {
		writeOpenAIPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
		for _, hopHeader := range []string{"Content-Length", "Transfer-Encoding", "Content-Encoding", "Connection", "Keep-Alive", "Set-Cookie"} {
			c.Writer.Header().Del(hopHeader)
		}
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.WriteHeader(resp.StatusCode)
	}
	var flusher http.Flusher
	if c != nil && c.Writer != nil {
		flusher, _ = c.Writer.(http.Flusher)
	}

	var (
		assets        []MediaCreationAsset
		outputSizes   []string
		outputCount   int
		inputImages   = parsed.InputImages
		sizeTier      = parsed.SizeTier
		outputTokens  int
		firstTokenMs  *int
		seenURLs      map[string]struct{}
		seenB64Hashes map[[32]byte]struct{}
		now           = time.Now().UTC()
	)
	isNonFinalSSEImageType := func(evType string) bool {
		lowerType := strings.ToLower(strings.TrimSpace(evType))
		return lowerType != "" && (strings.Contains(lowerType, "partial_image") ||
			strings.Contains(lowerType, "failed") ||
			lowerType == "error")
	}
	consumeImageObject := func(obj gjson.Result) {
		if (obj.Get("error").Exists() && obj.Get("error").Type != gjson.Null) ||
			obj.Get("partial_image_index").Exists() ||
			obj.Get("partial_image_b64").Exists() ||
			isNonFinalSSEImageType(obj.Get("type").String()) {
			return
		}
		sz := strings.TrimSpace(obj.Get("size").String())
		fmtStr := strings.TrimSpace(obj.Get("output_format").String())
		bgStr := truncateUTF8Runes(strings.TrimSpace(obj.Get("background").String()), 32)
		layerName := truncateUTF8Runes(strings.TrimSpace(obj.Get("name").String()), 80)
		var zIdx *int
		if zv := obj.Get("z_index"); zv.Exists() && zv.Type == gjson.Number {
			v := int(zv.Int())
			zIdx = &v
		}
		if imgURL := strings.TrimSpace(obj.Get("url").String()); isDirectUpstreamHTTPURL(imgURL) {
			if seenURLs == nil {
				seenURLs = make(map[string]struct{}, 4)
			}
			if _, dup := seenURLs[imgURL]; dup {
				return
			}
			seenURLs[imgURL] = struct{}{}
			if sz != "" {
				sizeTier = NormalizeSeedreamSizeTier(sz)
				outputSizes = append(outputSizes, sz)
			}
			assets = append(assets, MediaCreationAsset{
				URL:          imgURL,
				Source:       MediaCreationAssetSourceUpstreamURL,
				Size:         sz,
				OutputFormat: fmtStr,
				Background:   bgStr,
				ZIndex:       zIdx,
				Name:         layerName,
				ExpiresAt:    ParseSeedreamURLExpiry(imgURL, now),
			})
		} else if b64Str := strings.TrimSpace(obj.Get("b64_json").String()); b64Str != "" {
			sum := sha256.Sum256([]byte(b64Str))
			if seenB64Hashes == nil {
				seenB64Hashes = make(map[[32]byte]struct{}, 4)
			}
			if _, dup := seenB64Hashes[sum]; dup {
				return
			}
			seenB64Hashes[sum] = struct{}{}
			if sz != "" {
				sizeTier = NormalizeSeedreamSizeTier(sz)
				outputSizes = append(outputSizes, sz)
			}
			// b64_json 不落库正文，但记录 InlineOmitted 占位以确保断流前已交付的 base64 图片可被准确计数并计费。
			assets = append(assets, MediaCreationAsset{
				Source:       MediaCreationAssetSourceInlineOmitted,
				Size:         sz,
				OutputFormat: fmtStr,
				Background:   bgStr,
				ZIndex:       zIdx,
				Name:         layerName,
			})
		}
	}
	consumePayload := func(dataBytes []byte) {
		dataBytes = bytes.TrimSpace(dataBytes)
		if len(dataBytes) == 0 || bytes.Equal(dataBytes, []byte("[DONE]")) || !gjson.ValidBytes(dataBytes) {
			return
		}
		root := gjson.ParseBytes(dataBytes)
		if u := root.Get("usage"); u.Exists() {
			if gi := int(u.Get("generated_images").Int()); gi > outputCount {
				outputCount = gi
			}
			if inVal := u.Get("input_images"); inVal.Exists() && inVal.Type == gjson.Number {
				inputImages = max(inputImages, int(inVal.Int()))
			}
			if ot := int(u.Get("output_tokens").Int()); ot > outputTokens {
				outputTokens = ot
			}
		}
		if isNonFinalSSEImageType(root.Get("type").String()) {
			return
		}
		if root.IsArray() {
			for _, elem := range root.Array() {
				consumeImageObject(elem)
			}
			return
		}
		if dataArr := root.Get("data"); dataArr.Exists() && dataArr.IsArray() {
			for _, elem := range dataArr.Array() {
				consumeImageObject(elem)
			}
			return
		}
		consumeImageObject(root)
	}

	// 使用带上限保护的 bufio.Reader 逐行读取（上限与媒体响应体积策略对齐），
	// 支持标准多行 data: 事件合并以及无空行分隔的紧凑 JSON SSE 帧。
	reader := bufio.NewReaderSize(bodyReader, 64*1024)
	maxLineBytes := resolveUpstreamResponseReadLimit(s.cfg)
	clientDisconnected := c == nil || c.Writer == nil
	var pendingData [][]byte
	flushPendingData := func() {
		if len(pendingData) == 0 {
			return
		}
		joined := bytes.Join(pendingData, []byte("\n"))
		pendingData = pendingData[:0]
		consumePayload(joined)
	}
	var streamErr error
	for {
		line, readErr := readSeedreamSSELine(reader, maxLineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			streamErr = readErr
			break
		}
		if len(line) > 0 || readErr == nil {
			if firstTokenMs == nil && len(bytes.TrimSpace(line)) > 0 {
				ms := int(time.Since(started).Milliseconds())
				firstTokenMs = &ms
			}
			if !clientDisconnected {
				if _, writeErr := c.Writer.Write(line); writeErr != nil {
					clientDisconnected = true
				} else if _, writeErr := c.Writer.Write([]byte("\n")); writeErr != nil {
					clientDisconnected = true
				} else if flusher != nil {
					flusher.Flush()
				}
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				flushPendingData()
			} else if bytes.HasPrefix(trimmed, []byte("data:")) {
				rawPart := strings.TrimPrefix(string(trimmed), "data:")
				rawPart = strings.TrimPrefix(rawPart, " ")
				if len(pendingData) > 0 {
					prevJoined := bytes.Join(pendingData, []byte("\n"))
					if gjson.ValidBytes(bytes.TrimSpace(prevJoined)) || bytes.Equal(bytes.TrimSpace(prevJoined), []byte("[DONE]")) {
						flushPendingData()
					}
				}
				pendingData = append(pendingData, []byte(rawPart))
			} else if bytes.HasPrefix(trimmed, []byte("event:")) {
				flushPendingData()
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	flushPendingData()
	if len(assets) > outputCount {
		outputCount = len(assets)
	}
	if streamErr != nil && outputCount <= 0 && len(assets) == 0 {
		return nil, streamErr
	}
	firstOutputSize := ""
	if len(outputSizes) > 0 {
		firstOutputSize = outputSizes[0]
	}
	res := &OpenAIForwardResult{
		RequestID:        strings.TrimSpace(resp.Header.Get("X-Request-Id")),
		Model:            parsed.Model,
		UpstreamModel:    upstreamModel,
		Stream:           true,
		Duration:         time.Since(started),
		FirstTokenMs:     firstTokenMs,
		ResponseHeaders:  resp.Header.Clone(),
		ImageEndpoint:    true,
		ImageCount:       outputCount,
		ImageInputCount:  inputImages,
		ImageSize:        sizeTier,
		ImageInputSize:   parsed.Size,
		ImageOutputSize:  firstOutputSize,
		ImageOutputSizes: outputSizes,
		MediaAssets:      assets,
		Usage:            OpenAIUsage{OutputTokens: outputTokens},
	}
	ApplySeedreamImageBillingResolution(res)
	// 流式在已交付图片后发生中断时，同时返回部分结果与错误，确保已交付图片完成记账不漏扣。
	return res, streamErr
}

func readSeedreamSSELine(r *bufio.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = defaultUpstreamResponseReadMaxBytes
	}
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if int64(len(buf)+len(frag)) > maxBytes {
			return nil, fmt.Errorf("%w: sse line limit=%d", ErrUpstreamResponseBodyTooLarge, maxBytes)
		}
		buf = append(buf, frag...)
		if err == nil {
			return bytes.TrimRight(buf, "\r\n"), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(buf) > 0 {
			return bytes.TrimRight(buf, "\r\n"), io.EOF
		}
		return nil, err
	}
}

func parseSeedreamForwardResult(
	respBody []byte,
	headers http.Header,
	parsed *SeedreamParsedRequest,
	upstreamModel string,
	duration time.Duration,
) *OpenAIForwardResult {
	now := time.Now().UTC()
	createdTime := now
	if createdUnix := gjson.GetBytes(respBody, "created").Int(); createdUnix > 0 {
		createdTime = time.Unix(createdUnix, 0).UTC()
	}

	respModel := strings.TrimSpace(gjson.GetBytes(respBody, "model").String())
	if respModel == "" {
		respModel = upstreamModel
	}

	var assets []MediaCreationAsset
	var outputSizes []string
	var firstSize string
	successfulItems := 0
	dataArr := gjson.GetBytes(respBody, "data").Array()
	for _, item := range dataArr {
		itemSize := strings.TrimSpace(item.Get("size").String())
		itemFormat := strings.TrimSpace(item.Get("output_format").String())
		itemBg := truncateUTF8Runes(strings.TrimSpace(item.Get("background").String()), 32)
		itemName := truncateUTF8Runes(strings.TrimSpace(item.Get("name").String()), 80)
		var zIdx *int
		if zv := item.Get("z_index"); zv.Exists() && zv.Type == gjson.Number {
			v := int(zv.Int())
			zIdx = &v
		}
		rawURL := strings.TrimSpace(item.Get("url").String())
		hasURL := isDirectUpstreamHTTPURL(rawURL)
		hasB64 := strings.TrimSpace(item.Get("b64_json").String()) != ""
		if !hasURL && !hasB64 {
			// 跳过逐图错误项（如 {"error": ...}），不计入成功输出与尺寸统计。
			continue
		}
		successfulItems++
		if itemSize != "" {
			outputSizes = append(outputSizes, itemSize)
			if firstSize == "" {
				firstSize = itemSize
			}
		}
		if hasURL {
			assets = append(assets, MediaCreationAsset{
				URL:          rawURL,
				Source:       MediaCreationAssetSourceUpstreamURL,
				Size:         itemSize,
				OutputFormat: itemFormat,
				Background:   itemBg,
				ZIndex:       zIdx,
				Name:         itemName,
				ExpiresAt:    ParseSeedreamURLExpiry(rawURL, createdTime),
			})
		} else {
			assets = append(assets, MediaCreationAsset{
				Source:       MediaCreationAssetSourceInlineOmitted,
				Size:         itemSize,
				OutputFormat: itemFormat,
				Background:   itemBg,
				ZIndex:       zIdx,
				Name:         itemName,
			})
		}
	}

	usageObj := gjson.GetBytes(respBody, "usage")
	inputImages := parsed.InputImages
	if inVal := usageObj.Get("input_images"); inVal.Exists() && inVal.Type == gjson.Number {
		inputImages = max(parsed.InputImages, int(inVal.Int()))
	}
	generatedImages := successfulItems
	if genVal := usageObj.Get("generated_images"); genVal.Exists() && genVal.Type != gjson.Null {
		generatedImages = max(successfulItems, int(genVal.Int()))
	}
	outputTokens := max(0, int(usageObj.Get("output_tokens").Int()))

	sizeTier := parsed.SizeTier
	if firstSize != "" {
		sizeTier = NormalizeSeedreamSizeTier(firstSize)
	}

	reqID := ""
	if headers != nil {
		reqID = strings.TrimSpace(headers.Get("X-Request-Id"))
	}

	res := &OpenAIForwardResult{
		RequestID:             reqID,
		Model:                 parsed.Model,
		UpstreamModel:         upstreamModel,
		UpstreamResponseModel: respModel,
		Stream:                parsed.Stream,
		Duration:              duration,
		ResponseHeaders:       headers.Clone(),
		ImageEndpoint:         true,
		ImageCount:            generatedImages,
		ImageInputCount:       inputImages,
		ImageSize:             sizeTier,
		ImageInputSize:        parsed.Size,
		ImageOutputSize:       firstSize,
		ImageOutputSizes:      outputSizes,
		MediaAssets:           assets,
		Usage: OpenAIUsage{
			OutputTokens: outputTokens,
		},
	}
	ApplySeedreamImageBillingResolution(res)
	return res
}
