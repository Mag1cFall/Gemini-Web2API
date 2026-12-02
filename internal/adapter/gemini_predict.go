package adapter

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/gin-gonic/gin"
)

type geminiPredictMedia struct {
	BytesBase64Encoded string `json:"bytesBase64Encoded"`
	MimeType           string `json:"mimeType"`
	GCSURI             string `json:"gcsUri"`
	URI                string `json:"uri"`
}

type geminiPredictReferenceImage struct {
	ReferenceImage     *geminiPredictMedia `json:"referenceImage"`
	BytesBase64Encoded string              `json:"bytesBase64Encoded"`
	MimeType           string              `json:"mimeType"`
	GCSURI             string              `json:"gcsUri"`
	URI                string              `json:"uri"`
}

type geminiPredictInstance struct {
	Prompt          string                        `json:"prompt"`
	Image           *geminiPredictMedia           `json:"image"`
	Images          []geminiPredictMedia          `json:"images"`
	ReferenceImages []geminiPredictReferenceImage `json:"referenceImages"`
}

type geminiPredictRequest struct {
	Instances  []geminiPredictInstance    `json:"instances"`
	Parameters map[string]json.RawMessage `json:"parameters"`
}

func imageModel(pool *balancer.AccountPool, id string) bool {
	model, ok := findModel(pool, id)
	return ok && model.Feature == gemini.FeatureImage
}

// normalizeGeminiAspectRatio 规范化图片宽高比；auto 与 1K/2K/4K 等分辨率挡位按未指定处理，WxH 约分为 W:H
func normalizeGeminiAspectRatio(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "auto") || imageResolutionTier(trimmed) {
		return ""
	}
	if _, canonical, ok := gemini.ParseAspectRatio(trimmed, false); ok {
		return canonical
	}
	return trimmed
}

func imageResolutionTier(value string) bool {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "1K", "2K", "4K":
		return true
	default:
		return false
	}
}

func collectPredictMedia(instance geminiPredictInstance) []geminiPredictMedia {
	items := make([]geminiPredictMedia, 0, 1+len(instance.Images)+len(instance.ReferenceImages))
	appendIfValid := func(item geminiPredictMedia) {
		if strings.TrimSpace(item.BytesBase64Encoded) == "" &&
			strings.TrimSpace(item.URI) == "" &&
			strings.TrimSpace(item.GCSURI) == "" {
			return
		}
		items = append(items, item)
	}
	if instance.Image != nil {
		appendIfValid(*instance.Image)
	}
	for _, img := range instance.Images {
		appendIfValid(img)
	}
	for _, ref := range instance.ReferenceImages {
		if ref.ReferenceImage != nil {
			appendIfValid(*ref.ReferenceImage)
			continue
		}
		appendIfValid(geminiPredictMedia{
			BytesBase64Encoded: ref.BytesBase64Encoded,
			MimeType:           ref.MimeType,
			GCSURI:             ref.GCSURI,
			URI:                ref.URI,
		})
	}
	return items
}

func firstParam(params map[string]json.RawMessage, keys ...string) (json.RawMessage, bool) {
	for _, key := range keys {
		if raw, ok := params[key]; ok && len(raw) > 0 && string(raw) != "null" {
			return raw, true
		}
	}
	return nil, false
}

func parsePredictParameters(params map[string]json.RawMessage) (sampleCount int, aspectRatio string, unsupported []string, err error) {
	sampleCount = 1
	if raw, ok := firstParam(params, "sampleCount", "sample_count"); ok {
		var count protoInt
		if err := json.Unmarshal(raw, &count); err != nil {
			return 0, "", nil, fmt.Errorf("parameters.sampleCount 必须是整数")
		}
		if count < 1 || count > 4 {
			return 0, "", nil, fmt.Errorf("parameters.sampleCount 必须在 1 到 4 之间")
		}
		sampleCount = int(count)
	}
	if raw, ok := firstParam(params, "aspectRatio", "aspect_ratio"); ok {
		var ratio string
		if err := json.Unmarshal(raw, &ratio); err != nil {
			return 0, "", nil, fmt.Errorf("parameters.aspectRatio 必须是字符串")
		}
		aspectRatio = normalizeGeminiAspectRatio(ratio)
	}
	for field := range params {
		switch field {
		case "sampleCount", "sample_count", "aspectRatio", "aspect_ratio", "outputOptions", "output_options":
		default:
			unsupported = append(unsupported, "parameters."+field)
		}
	}
	sort.Strings(unsupported)
	return sampleCount, aspectRatio, unsupported, nil
}

func resolvePredictMedia(ctx context.Context, client *gemini.Client, items []geminiPredictMedia) ([]gemini.FileData, error) {
	files := make([]gemini.FileData, 0, len(items))
	for idx, item := range items {
		mimeType := strings.TrimSpace(item.MimeType)
		if b64 := strings.TrimSpace(item.BytesBase64Encoded); b64 != "" {
			if dataMime, rawData, ok := splitDataURL(b64); ok {
				mimeType = cmp.Or(mimeType, dataMime)
				b64 = rawData
			}
			data, err := decodeBase64(b64)
			if err != nil {
				return nil, fmt.Errorf("image.bytesBase64Encoded: %w", err)
			}
			if mimeType == "" {
				mimeType = strings.Split(http.DetectContentType(data), ";")[0]
			}
			files = append(files, gemini.FileData{
				Data:     data,
				FileName: fmt.Sprintf("image_%d%s", idx, mimeTypeToExt(mimeType)),
				MimeType: mimeType,
			})
			continue
		}
		uri := cmp.Or(strings.TrimSpace(item.URI), strings.TrimSpace(item.GCSURI))
		if uri == "" {
			continue
		}
		if id, ok := storedFileID(uri); ok && (!strings.Contains(uri, "://") || strings.Contains(uri, "/v1beta/files/") || strings.Contains(uri, "/v1/files/")) {
			file, err := storedFileData(ctx, id)
			if err != nil {
				return nil, err
			}
			if mimeType != "" {
				file.MimeType = mimeType
			}
			files = append(files, *file)
			continue
		}
		data, err := fetchRemoteMedia(ctx, client, uri)
		if err != nil {
			return nil, fmt.Errorf("下载参考图片失败: %w", err)
		}
		if mimeType == "" {
			mimeType = strings.Split(http.DetectContentType(data), ";")[0]
		}
		files = append(files, gemini.FileData{
			Data:     data,
			FileName: fmt.Sprintf("image_%d%s", idx, mimeTypeToExt(mimeType)),
			MimeType: mimeType,
		})
	}
	return files, nil
}

// geminiImagePredict 处理 Gemini Imagen 风格 models/{model}:predict，支持文生图与单/多图参考图生图
func geminiImagePredict(c *gin.Context, pool *balancer.AccountPool, model string) {
	var request geminiPredictRequest
	if err := decodeGeminiRequest(c, &request); err != nil {
		writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	if len(request.Instances) == 0 {
		writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "instances must contain at least one instance")
		return
	}
	instance := request.Instances[0]
	mediaSpecs := collectPredictMedia(instance)
	if strings.TrimSpace(instance.Prompt) == "" && len(mediaSpecs) == 0 {
		writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "instances[0] must contain a prompt or at least one image")
		return
	}
	if len(mediaSpecs) > maxInputImages {
		writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", fmt.Sprintf("at most %d input images are supported", maxInputImages))
		return
	}
	sampleCount, aspectRatio, unsupported, err := parsePredictParameters(request.Parameters)
	if err != nil {
		writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	logging.FromContext(c.Request.Context()).Begin("gemini", model, false, 1, 0)
	if err := awaitModel(c, pool, model); err != nil {
		writeGeminiError(c, upstreamStatus(err), geminiUpstreamStatus(err), err.Error())
		return
	}
	setUnsupportedParameters(c, unsupported)

	defer startNonstreamKeepalive(c)()
	predictions := make([]gin.H, 0, sampleCount)
	for index := 0; index < sampleCount && len(predictions) < sampleCount; index++ {
		responseID := fmt.Sprintf("predict_%d_%d", index, len(predictions))
		result, accountID, err := runGeneration(
			c.Request.Context(), pool, "", sessionContinue, model, responseID, generationMedia{requireImage: true, aspectRatio: aspectRatio}, gemini.ThinkingLow, ToolBridge{},
			func(client *gemini.Client, _ bool) (string, []gemini.FileData, error) {
				files, err := resolvePredictMedia(c.Request.Context(), client, mediaSpecs)
				if err != nil {
					return "", nil, err
				}
				return instance.Prompt, files, nil
			}, nil, nil,
		)
		c.Set("account_id", accountID)
		if err != nil {
			writeGeminiError(c, upstreamStatus(err), geminiUpstreamStatus(err), err.Error())
			return
		}
		for _, image := range result.Accumulator.Primary().Media {
			if len(predictions) == sampleCount {
				break
			}
			if image.Type != gemini.MediaGeneratedImage {
				continue
			}
			data, err := result.Client.FetchMediaContent(c.Request.Context(), image)
			if err != nil {
				writeGeminiError(c, upstreamStatus(err), "INTERNAL", err.Error())
				return
			}
			mimeType := strings.Split(http.DetectContentType(data), ";")[0]
			if mimeType == "" || mimeType == "application/octet-stream" {
				mimeType = cmp.Or(image.MIMEType, "image/png")
			}
			predictions = append(predictions, gin.H{
				"bytesBase64Encoded": base64.StdEncoding.EncodeToString(data),
				"mimeType":           mimeType,
			})
		}
	}
	if len(predictions) == 0 {
		writeGeminiError(c, http.StatusBadGateway, "INTERNAL", "Upstream returned no generated images")
		return
	}
	c.JSON(http.StatusOK, gin.H{"predictions": predictions})
}
