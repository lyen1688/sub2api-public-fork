package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const defaultSeedreamImageTestPrompt = "一只戴着宇航员头盔的可爱橘猫贴纸，柔和干净的浅色背景，精致插画细节"

func normalizeSeedreamTestSize(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "2K", nil
	}
	if strings.EqualFold(trimmed, "adaptive") {
		return "adaptive", nil
	}
	upper := strings.ToUpper(trimmed)
	switch upper {
	case "1K", "1.5K", "2K", "3K", "4K":
		return upper, nil
	}
	normalized := strings.ReplaceAll(strings.ToLower(trimmed), "×", "x")
	parts := strings.Split(normalized, "x")
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid image size %q: expected 1K/1.5K/2K/3K/adaptive or WxH (e.g. 2048x2048)", raw)
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w < 256 || h < 256 || w > 8192 || h > 8192 {
		return "", fmt.Errorf("invalid image dimensions %q: width and height must be between 256 and 8192", raw)
	}
	return fmt.Sprintf("%dx%d", w, h), nil
}

func normalizeSeedreamTestOutputFormat(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "":
		return "", nil
	case "jpg", "jpeg":
		return "jpeg", nil
	case "png":
		return "png", nil
	default:
		return "", fmt.Errorf("unsupported output_format %q (allowed: jpeg, png)", raw)
	}
}

func normalizeSeedreamTestResponseFormat(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "", "url":
		return "url", nil
	case "b64_json":
		return "b64_json", nil
	default:
		return "", fmt.Errorf("unsupported response_format %q (allowed: url, b64_json)", raw)
	}
}

func resolveSeedreamTestModel(account *Account, requested string) (clientModel string, upstreamModel string) {
	clientModel = strings.TrimSpace(requested)
	if clientModel == "" {
		if account != nil {
			mapping := account.GetModelMapping()
			if len(mapping) > 0 {
				if _, ok := mapping[SeedreamDefaultModelID]; ok {
					clientModel = SeedreamDefaultModelID
				} else {
					for k := range mapping {
						if trimmed := strings.TrimSpace(k); trimmed != "" && !strings.Contains(trimmed, "*") {
							clientModel = trimmed
							break
						}
					}
				}
			}
		}
		if clientModel == "" {
			clientModel = SeedreamDefaultModelID
		}
	}
	upstreamModel = clientModel
	if account != nil {
		if mapped := strings.TrimSpace(account.GetMappedModel(clientModel)); mapped != "" {
			upstreamModel = mapped
		}
	}
	return clientModel, upstreamModel
}

func formatSeedreamUpstreamAPIError(statusCode int, body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if len(body) > 0 && gjson.ValidBytes(body) {
		code := strings.TrimSpace(gjson.GetBytes(body, "error.code").String())
		msg := strings.TrimSpace(gjson.GetBytes(body, "error.message").String())
		if msg == "" {
			msg = strings.TrimSpace(gjson.GetBytes(body, "message").String())
		}
		if code != "" && msg != "" {
			return fmt.Sprintf("Upstream returned HTTP %d (%s): %s", statusCode, code, msg)
		}
		if msg != "" {
			return fmt.Sprintf("Upstream returned HTTP %d: %s", statusCode, msg)
		}
	}
	if len(trimmed) > 500 {
		trimmed = trimmed[:500] + "..."
	}
	if trimmed == "" {
		return fmt.Sprintf("Upstream returned HTTP %d", statusCode)
	}
	return fmt.Sprintf("Upstream returned HTTP %d: %s", statusCode, trimmed)
}

func inferSeedreamImageMimeType(outputFormat string) string {
	switch strings.ToLower(strings.TrimSpace(outputFormat)) {
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

func formatSeedreamImageMimeCaption(mimeType, actualSize string) string {
	actualSize = strings.TrimSpace(actualSize)
	if actualSize == "" {
		return mimeType
	}
	tier := NormalizeSeedreamSizeTier(actualSize)
	if tier != "" && !strings.EqualFold(tier, actualSize) {
		return fmt.Sprintf("%s · %s (%s)", mimeType, actualSize, tier)
	}
	return fmt.Sprintf("%s · %s", mimeType, actualSize)
}

// testSeedreamAccountConnection 对 Seedream 账号执行真实的火山方舟 /api/v3/images/generations 生图连接测试。
func (s *AccountTestService) testSeedreamAccountConnection(
	c *gin.Context,
	account *Account,
	modelID string,
	prompt string,
	opts AccountTestOptions,
) error {
	ctx := c.Request.Context()
	apiKey := strings.TrimSpace(account.GetCredential("api_key"))
	if apiKey == "" {
		return s.sendErrorAndEnd(c, "Seedream account has no API key configured")
	}

	rawBase := strings.TrimSpace(account.GetCredential("base_url"))
	if rawBase == "" {
		rawBase = DefaultSeedreamBaseURL
	}
	validatedBase, err := s.validateUpstreamBaseURL(rawBase)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid Seedream base URL: %s", err.Error()))
	}
	apiURL := buildSeedreamImagesURL(validatedBase)

	sizeVal, err := normalizeSeedreamTestSize(opts.ImageSize)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}
	outputFmt, err := normalizeSeedreamTestOutputFormat(opts.OutputFormat)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}
	respFmt, err := normalizeSeedreamTestResponseFormat(opts.ResponseFormat)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}
	watermark := false
	if opts.Watermark != nil {
		watermark = *opts.Watermark
	}

	promptText := strings.TrimSpace(prompt)
	if promptText == "" {
		promptText = defaultSeedreamImageTestPrompt
	}

	clientModel, upstreamModel := resolveSeedreamTestModel(account, modelID)
	displayModel := clientModel
	if !strings.EqualFold(clientModel, upstreamModel) {
		displayModel = fmt.Sprintf("%s → %s", clientModel, upstreamModel)
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	s.sendEvent(c, TestEvent{Type: "test_start", Model: displayModel})

	payload := map[string]any{
		"model":           upstreamModel,
		"prompt":          promptText,
		"size":            sizeVal,
		"response_format": respFmt,
		"watermark":       watermark,
	}
	if outputFmt != "" {
		payload["output_format"] = outputFmt
	}
	if opts.Stream {
		payload["stream"] = true
	}

	hasRefImage := strings.TrimSpace(opts.ImageDataURL) != ""
	if hasRefImage {
		normalizedImg, normErr := normalizeAccountTestImageDataURL(strings.TrimSpace(opts.ImageDataURL))
		if normErr != nil {
			return s.sendErrorAndEnd(c, normErr.Error())
		}
		payload["image"] = normalizedImg
	}

	modeDesc := "JSON"
	if opts.Stream {
		modeDesc = "SSE Stream"
	}
	fmtDesc := outputFmt
	if fmtDesc == "" {
		fmtDesc = "auto"
	}
	s.sendEvent(c, TestEvent{
		Type: "status",
		Text: fmt.Sprintf("POST %s (size=%s, response_format=%s, output_format=%s, watermark=%v, mode=%s, ref_image=%v)",
			apiURL, sizeVal, respFmt, fmtDesc, watermark, modeDesc, hasRefImage),
	})

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to marshal Seedream test request")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create Seedream HTTP request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	if opts.Stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	account.ApplyHeaderOverrides(req.Context(), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	started := time.Now()
	var tlsProfile *tlsfingerprint.Profile
	if s.tlsFPProfileService != nil {
		tlsProfile = s.tlsFPProfileService.ResolveTLSProfile(account)
	}
	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, tlsProfile)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Seedream upstream request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return s.sendErrorAndEnd(c, formatSeedreamUpstreamAPIError(resp.StatusCode, errBody))
	}

	contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if strings.Contains(contentType, "text/event-stream") {
		return s.consumeSeedreamTestSSE(c, resp.Body, outputFmt, started)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to read Seedream response: %s", err.Error()))
	}
	if opts.Stream && looksLikeSeedreamSSEBody(body) {
		return s.consumeSeedreamTestSSE(c, bytes.NewReader(body), outputFmt, started)
	}
	return s.consumeSeedreamTestJSON(c, body, outputFmt, started)
}

func (s *AccountTestService) consumeSeedreamTestJSON(
	c *gin.Context,
	body []byte,
	requestedOutputFmt string,
	started time.Time,
) error {
	if !gjson.ValidBytes(body) {
		return s.sendErrorAndEnd(c, "Invalid JSON response from Seedream upstream")
	}
	if topErr := gjson.GetBytes(body, "error"); topErr.Exists() && topErr.Type != gjson.Null {
		return s.sendErrorAndEnd(c, formatSeedreamUpstreamAPIError(http.StatusOK, body))
	}

	dataArr := gjson.GetBytes(body, "data")
	if !dataArr.IsArray() || len(dataArr.Array()) == 0 {
		return s.sendErrorAndEnd(c, "Seedream upstream returned empty data array")
	}

	imageCount := 0
	var sizes []string
	var itemErrors []string

	for _, item := range dataArr.Array() {
		if itemErr := item.Get("error"); itemErr.Exists() && itemErr.Type != gjson.Null {
			code := strings.TrimSpace(itemErr.Get("code").String())
			msg := strings.TrimSpace(itemErr.Get("message").String())
			if code != "" || msg != "" {
				itemErrors = append(itemErrors, fmt.Sprintf("%s: %s", code, msg))
			}
			continue
		}
		actualSize := strings.TrimSpace(item.Get("size").String())
		fmtStr := strings.TrimSpace(item.Get("output_format").String())
		if fmtStr == "" {
			fmtStr = requestedOutputFmt
		}
		mimeType := inferSeedreamImageMimeType(fmtStr)
		caption := formatSeedreamImageMimeCaption(mimeType, actualSize)

		b64 := strings.TrimSpace(item.Get("b64_json").String())
		rawURL := strings.TrimSpace(item.Get("url").String())
		switch {
		case b64 != "":
			s.sendEvent(c, TestEvent{
				Type:     "image",
				ImageURL: "data:" + mimeType + ";base64," + b64,
				MimeType: caption,
			})
			imageCount++
			if actualSize != "" {
				sizes = append(sizes, actualSize)
			}
		case isDirectUpstreamHTTPURL(rawURL):
			s.sendEvent(c, TestEvent{
				Type:     "image",
				ImageURL: rawURL,
				MimeType: caption,
			})
			imageCount++
			if actualSize != "" {
				sizes = append(sizes, actualSize)
			}
		}
	}

	if imageCount == 0 {
		if len(itemErrors) > 0 {
			return s.sendErrorAndEnd(c, "Seedream generation returned 0 images ("+strings.Join(itemErrors, "; ")+")")
		}
		return s.sendErrorAndEnd(c, "No valid image URL or b64_json returned from Seedream upstream")
	}

	elapsed := time.Since(started).Round(time.Millisecond)
	genCount := gjson.GetBytes(body, "usage.generated_images").Int()
	if genCount <= 0 {
		genCount = int64(imageCount)
	}
	inImages := gjson.GetBytes(body, "usage.input_images").Int()
	outTokens := gjson.GetBytes(body, "usage.output_tokens").Int()

	var summary strings.Builder
	fmt.Fprintf(&summary, "Generated %d image(s) in %s", genCount, elapsed)
	if len(sizes) > 0 {
		fmt.Fprintf(&summary, " | size: %s", strings.Join(sizes, ", "))
	}
	if inImages > 0 {
		fmt.Fprintf(&summary, " | input_images: %d", inImages)
	}
	if outTokens > 0 {
		fmt.Fprintf(&summary, " | output_tokens: %d", outTokens)
	}
	if len(itemErrors) > 0 {
		fmt.Fprintf(&summary, "\nPartial item warnings: %s", strings.Join(itemErrors, "; "))
	}

	s.sendEvent(c, TestEvent{Type: "content", Text: summary.String()})
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

func (s *AccountTestService) consumeSeedreamTestSSE(
	c *gin.Context,
	bodyReader io.Reader,
	requestedOutputFmt string,
	started time.Time,
) error {
	reader := bufio.NewReaderSize(bodyReader, 64*1024)
	const maxSSELineBytes = 32 << 20

	var (
		dataLines  []string
		imageCount int
		sizes      []string
		itemErrors []string
		outTokens  int64
	)

	handleEventPayload := func(payload string) error {
		payload = strings.TrimSpace(payload)
		if payload == "" || payload == "[DONE]" || !gjson.Valid(payload) {
			return nil
		}
		evType := strings.TrimSpace(gjson.Get(payload, "type").String())
		if evType == "error" || (gjson.Get(payload, "error").Exists() && gjson.Get(payload, "error").Type != gjson.Null && evType != "image_generation.partial_failed") {
			return fmt.Errorf("%s", formatSeedreamUpstreamAPIError(http.StatusOK, []byte(payload)))
		}
		if evType == "image_generation.partial_failed" {
			code := strings.TrimSpace(gjson.Get(payload, "error.code").String())
			msg := strings.TrimSpace(gjson.Get(payload, "error.message").String())
			if code != "" || msg != "" {
				itemErrors = append(itemErrors, fmt.Sprintf("%s: %s", code, msg))
			}
			return nil
		}
		if tok := gjson.Get(payload, "usage.output_tokens").Int(); tok > 0 {
			outTokens = tok
		}

		emitOne := func(node gjson.Result) {
			actualSize := strings.TrimSpace(node.Get("size").String())
			fmtStr := strings.TrimSpace(node.Get("output_format").String())
			if fmtStr == "" {
				fmtStr = requestedOutputFmt
			}
			mimeType := inferSeedreamImageMimeType(fmtStr)
			caption := formatSeedreamImageMimeCaption(mimeType, actualSize)

			b64 := strings.TrimSpace(node.Get("b64_json").String())
			rawURL := strings.TrimSpace(node.Get("url").String())
			switch {
			case b64 != "":
				s.sendEvent(c, TestEvent{
					Type:     "image",
					ImageURL: "data:" + mimeType + ";base64," + b64,
					MimeType: caption,
				})
				imageCount++
				if actualSize != "" {
					sizes = append(sizes, actualSize)
				}
			case isDirectUpstreamHTTPURL(rawURL):
				s.sendEvent(c, TestEvent{
					Type:     "image",
					ImageURL: rawURL,
					MimeType: caption,
				})
				imageCount++
				if actualSize != "" {
					sizes = append(sizes, actualSize)
				}
			}
		}

		if dataArr := gjson.Get(payload, "data"); dataArr.IsArray() {
			for _, item := range dataArr.Array() {
				emitOne(item)
			}
		} else {
			emitOne(gjson.Parse(payload))
		}
		return nil
	}

	for {
		lineBytes, readErr := readSeedreamSSELine(reader, maxSSELineBytes)
		line := strings.TrimRight(string(lineBytes), "\r\n")
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		} else if line == "" && len(dataLines) > 0 {
			joined := strings.Join(dataLines, "\n")
			dataLines = dataLines[:0]
			if err := handleEventPayload(joined); err != nil {
				return s.sendErrorAndEnd(c, err.Error())
			}
		}
		if readErr != nil {
			if len(dataLines) > 0 {
				joined := strings.Join(dataLines, "\n")
				if err := handleEventPayload(joined); err != nil {
					return s.sendErrorAndEnd(c, err.Error())
				}
			}
			if readErr != io.EOF {
				return s.sendErrorAndEnd(c, fmt.Sprintf("Seedream SSE stream interrupted: %s", readErr.Error()))
			}
			break
		}
	}

	if imageCount == 0 {
		if len(itemErrors) > 0 {
			return s.sendErrorAndEnd(c, "Seedream SSE returned 0 images ("+strings.Join(itemErrors, "; ")+")")
		}
		return s.sendErrorAndEnd(c, "Seedream SSE stream completed without any generated image")
	}

	elapsed := time.Since(started).Round(time.Millisecond)
	var summary strings.Builder
	fmt.Fprintf(&summary, "Streamed %d image(s) in %s", imageCount, elapsed)
	if len(sizes) > 0 {
		fmt.Fprintf(&summary, " | size: %s", strings.Join(sizes, ", "))
	}
	if outTokens > 0 {
		fmt.Fprintf(&summary, " | output_tokens: %d", outTokens)
	}
	s.sendEvent(c, TestEvent{Type: "content", Text: summary.String()})
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}
