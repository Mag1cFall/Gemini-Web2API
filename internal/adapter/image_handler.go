package adapter

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/gin-gonic/gin"
)

const maxInputImages = 10

// ImageGenerationRequest 表示 OpenAI 图片生成请求
type ImageGenerationRequest struct {
	Prompt            string          `json:"prompt"`
	Model             string          `json:"model,omitempty"`
	N                 int             `json:"n,omitempty"`
	Size              string          `json:"size,omitempty"`
	AspectRatio       string          `json:"aspect_ratio,omitempty"`
	ResponseFormat    string          `json:"response_format,omitempty"`
	Quality           string          `json:"quality,omitempty"`
	Style             string          `json:"style,omitempty"`
	Stream            bool            `json:"stream,omitempty"`
	PartialImages     *int            `json:"partial_images,omitempty"`
	OutputFormat      string          `json:"output_format,omitempty"`
	OutputCompression *int            `json:"output_compression,omitempty"`
	FrameCount        *int            `json:"frame_count,omitempty"`
	FrameDurationMS   *int            `json:"frame_duration_ms,omitempty"`
	Complexity        string          `json:"complexity,omitempty"`
	Background        string          `json:"background,omitempty"`
	User              string          `json:"user,omitempty"`
	InputFidelity     string          `json:"input_fidelity,omitempty"`
	Moderation        string          `json:"moderation,omitempty"`
	Image             json.RawMessage `json:"image,omitempty"`
	Images            json.RawMessage `json:"images,omitempty"`
	Markup            json.RawMessage `json:"markup,omitempty"`
}

type imageInputSpec struct {
	data     []byte
	filename string
	mimeType string
	ref      string
	fileID   string
}

// ImageGenerationHandler 处理 OpenAI 图片生成（兼容携带 image/images 参考图）
func ImageGenerationHandler(pool *balancer.AccountPool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var request ImageGenerationRequest
		err := decodeRequest(c, &request)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		inputs, err := parseJSONImageInputs(request.Image, request.Images, request.Markup)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		handleImageRequest(c, pool, request, inputs)
	}
}

// ImageEditHandler 处理 OpenAI 图片编辑（同时支持 multipart/form-data 多图与 application/json 多图）
func ImageEditHandler(pool *balancer.AccountPool) gin.HandlerFunc {
	return func(c *gin.Context) {
		contentType := strings.ToLower(strings.TrimSpace(c.GetHeader("Content-Type")))
		if strings.HasPrefix(contentType, "application/json") {
			var request ImageGenerationRequest
			if err := decodeRequest(c, &request); err != nil {
				writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
				return
			}
			inputs, err := parseJSONImageInputs(request.Image, request.Images, request.Markup)
			if err != nil {
				writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
				return
			}
			if len(inputs) == 0 {
				writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "image is required")
				return
			}
			handleImageRequest(c, pool, request, inputs)
			return
		}

		if err := c.Request.ParseMultipartForm(32 << 20); err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		defer c.Request.MultipartForm.RemoveAll()
		if len(c.Request.MultipartForm.File["mask"]) != 0 {
			writeOpenAIError(c, http.StatusBadRequest, "unsupported_parameter", "mask is not supported by Gemini Web image editing")
			return
		}

		request := ImageGenerationRequest{
			Prompt: c.PostForm("prompt"), Model: c.PostForm("model"), Size: c.PostForm("size"), AspectRatio: c.PostForm("aspect_ratio"),
			ResponseFormat: c.PostForm("response_format"), Quality: c.PostForm("quality"), Style: c.PostForm("style"),
			OutputFormat: c.PostForm("output_format"), Complexity: c.PostForm("complexity"), Background: c.PostForm("background"),
			User: c.PostForm("user"), InputFidelity: c.PostForm("input_fidelity"), Moderation: c.PostForm("moderation"),
		}
		if rawN := strings.TrimSpace(c.PostForm("n")); rawN != "" {
			n, err := strconv.Atoi(rawN)
			if err != nil {
				writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "n must be an integer")
				return
			}
			request.N = n
		}
		if raw := strings.TrimSpace(c.PostForm("stream")); raw != "" {
			stream, err := strconv.ParseBool(raw)
			if err != nil {
				writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "stream must be a boolean")
				return
			}
			request.Stream = stream
		}
		for name, target := range map[string]**int{
			"partial_images":     &request.PartialImages,
			"output_compression": &request.OutputCompression,
			"frame_count":        &request.FrameCount,
			"frame_duration_ms":  &request.FrameDurationMS,
		} {
			raw := strings.TrimSpace(c.PostForm(name))
			if raw == "" {
				continue
			}
			value, err := strconv.Atoi(raw)
			if err != nil {
				writeOpenAIError(c, http.StatusBadRequest, "invalid_request", name+" must be an integer")
				return
			}
			*target = &value
		}

		inputs, err := collectMultipartImageInputs(c.Request.MultipartForm)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if len(inputs) == 0 {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "image is required")
			return
		}
		handleImageRequest(c, pool, request, inputs)
	}
}

func collectMultipartImageInputs(form *multipart.Form) ([]imageInputSpec, error) {
	if form == nil {
		return nil, nil
	}
	keys := []string{"image", "image[]", "images", "images[]", "markup"}
	var inputs []imageInputSpec
	for _, key := range keys {
		for _, header := range form.File[key] {
			file, err := header.Open()
			if err != nil {
				return nil, err
			}
			data, readErr := io.ReadAll(file)
			file.Close()
			if readErr != nil {
				return nil, readErr
			}
			filename := strings.TrimSpace(header.Filename)
			if filename == "" {
				filename = fmt.Sprintf("image_%d.bin", len(inputs))
			}
			inputs = append(inputs, imageInputSpec{data: data, filename: filename})
		}
		for _, val := range form.Value[key] {
			val = strings.TrimSpace(val)
			if val == "" {
				continue
			}
			inputs = append(inputs, imageInputSpec{ref: val})
		}
	}
	return inputs, nil
}

func parseJSONImageInputs(fields ...json.RawMessage) ([]imageInputSpec, error) {
	var inputs []imageInputSpec
	for _, raw := range fields {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		if trimmed[0] == '[' {
			var items []json.RawMessage
			if err := json.Unmarshal(trimmed, &items); err != nil {
				return nil, fmt.Errorf("images 必须是数组: %w", err)
			}
			for _, item := range items {
				spec, ok, err := parseSingleJSONImageInput(item)
				if err != nil {
					return nil, err
				}
				if ok {
					inputs = append(inputs, spec)
				}
			}
			continue
		}
		spec, ok, err := parseSingleJSONImageInput(trimmed)
		if err != nil {
			return nil, err
		}
		if ok {
			inputs = append(inputs, spec)
		}
	}
	return inputs, nil
}

func parseSingleJSONImageInput(raw json.RawMessage) (imageInputSpec, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return imageInputSpec{}, false, nil
	}
	var str string
	if json.Unmarshal(trimmed, &str) == nil {
		str = strings.TrimSpace(str)
		if str == "" {
			return imageInputSpec{}, false, nil
		}
		return imageInputSpec{ref: str}, true, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return imageInputSpec{}, false, fmt.Errorf("输入图片格式无效，应为 URL、data URI、file_id 或图片对象")
	}
	var spec imageInputSpec
	_ = json.Unmarshal(obj["file_id"], &spec.fileID)
	_ = json.Unmarshal(obj["filename"], &spec.filename)
	_ = json.Unmarshal(obj["mime_type"], &spec.mimeType)
	var b64 string
	_ = json.Unmarshal(obj["b64_json"], &b64)
	if b64 == "" {
		_ = json.Unmarshal(obj["data"], &b64)
	}
	if b64 != "" {
		spec.ref = b64
	}
	if spec.ref == "" && len(obj["image_url"]) > 0 {
		var s string
		if json.Unmarshal(obj["image_url"], &s) == nil {
			spec.ref = s
		} else {
			var nested struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal(obj["image_url"], &nested)
			spec.ref = nested.URL
		}
	}
	if spec.ref == "" {
		_ = json.Unmarshal(obj["url"], &spec.ref)
	}
	if spec.ref == "" {
		_ = json.Unmarshal(obj["markup"], &spec.ref)
	}
	spec.fileID = strings.TrimSpace(spec.fileID)
	spec.ref = strings.TrimSpace(spec.ref)
	if spec.fileID == "" && spec.ref == "" {
		return imageInputSpec{}, false, nil
	}
	return spec, true, nil
}

func resolveImageInputs(ctx context.Context, client *gemini.Client, specs []imageInputSpec) ([]gemini.FileData, error) {
	files := make([]gemini.FileData, 0, len(specs))
	for idx, spec := range specs {
		if len(spec.data) > 0 {
			filename := strings.TrimSpace(spec.filename)
			if filename == "" {
				filename = fmt.Sprintf("image_%d%s", idx, mimeTypeToExt(cmp.Or(spec.mimeType, http.DetectContentType(spec.data))))
			}
			files = append(files, gemini.FileData{Data: spec.data, FileName: filename, MimeType: spec.mimeType})
			continue
		}
		if spec.fileID != "" {
			file, err := storedFileData(ctx, spec.fileID)
			if err != nil {
				return nil, err
			}
			if spec.mimeType != "" {
				file.MimeType = spec.mimeType
			}
			files = append(files, *file)
			continue
		}
		ref := strings.TrimSpace(spec.ref)
		if ref == "" {
			continue
		}
		if id, ok := storedFileID(ref); ok && (strings.HasPrefix(ref, "files/") || strings.Contains(ref, "/v1beta/files/") || strings.Contains(ref, "/v1/files/")) {
			file, err := storedFileData(ctx, id)
			if err != nil {
				return nil, err
			}
			files = append(files, *file)
			continue
		}
		if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
			data, err := fetchRemoteMedia(ctx, client, ref)
			if err != nil {
				return nil, fmt.Errorf("下载远程图片失败: %w", err)
			}
			mimeType := cmp.Or(spec.mimeType, strings.Split(http.DetectContentType(data), ";")[0])
			filename := cmp.Or(strings.TrimSpace(spec.filename), fmt.Sprintf("image_%d%s", idx, mimeTypeToExt(mimeType)))
			files = append(files, gemini.FileData{Data: data, FileName: filename, MimeType: mimeType})
			continue
		}
		if mimeType, rawData, ok := splitDataURL(ref); ok {
			data, err := decodeBase64(rawData)
			if err != nil {
				return nil, fmt.Errorf("图片 base64 解码失败: %w", err)
			}
			mimeType = cmp.Or(spec.mimeType, mimeType)
			filename := cmp.Or(strings.TrimSpace(spec.filename), fmt.Sprintf("image_%d%s", idx, mimeTypeToExt(mimeType)))
			files = append(files, gemini.FileData{Data: data, FileName: filename, MimeType: mimeType})
			continue
		}
		if strings.HasPrefix(ref, "file-") || strings.HasPrefix(ref, "file_") {
			file, err := storedFileData(ctx, ref)
			if err != nil {
				return nil, err
			}
			files = append(files, *file)
			continue
		}
		data, err := decodeBase64(ref)
		if err == nil && len(data) > 0 {
			mimeType := cmp.Or(spec.mimeType, strings.Split(http.DetectContentType(data), ";")[0])
			filename := cmp.Or(strings.TrimSpace(spec.filename), fmt.Sprintf("image_%d%s", idx, mimeTypeToExt(mimeType)))
			files = append(files, gemini.FileData{Data: data, FileName: filename, MimeType: mimeType})
			continue
		}
		if id, ok := storedFileID(ref); ok {
			if file, fileErr := storedFileData(ctx, id); fileErr == nil {
				files = append(files, *file)
				continue
			}
		}
		return nil, fmt.Errorf("无法解析输入图片（支持 URL、data URI、base64 或已上传 file_id）")
	}
	return files, nil
}

func handleImageRequest(c *gin.Context, pool *balancer.AccountPool, request ImageGenerationRequest, inputs []imageInputSpec) {
	logging.FromContext(c.Request.Context()).Begin("images", request.Model, request.Stream, 1, 0)
	if strings.TrimSpace(request.Prompt) == "" {
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "prompt is required")
		return
	}
	if len(inputs) > maxInputImages {
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", fmt.Sprintf("at most %d input images are supported", maxInputImages))
		return
	}
	aspectRatio, err := resolveImageAspectRatio(request.Size, request.AspectRatio)
	if err != nil {
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if request.Model == "" {
		request.Model = defaultImageModel(pool)
	}
	bindScope(c, pool, request.Model)
	if request.Model == "" {
		writeOpenAIError(c, http.StatusServiceUnavailable, "upstream_error", "No image model is available")
		return
	}
	if err := awaitModel(c, pool, request.Model); err != nil {
		writeOpenAIError(c, upstreamStatus(err), openAIUpstreamCode(err), err.Error())
		return
	}
	if request.N == 0 {
		request.N = 1
	}
	if request.N < 1 || request.N > 4 {
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "n must be between 1 and 4")
		return
	}
	if request.ResponseFormat == "" {
		request.ResponseFormat = "b64_json"
	}
	if request.ResponseFormat != "b64_json" && request.ResponseFormat != "url" {
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "response_format must be b64_json or url")
		return
	}
	isGIFModel := false
	if resolved, ok := findModel(pool, request.Model); ok && resolved.FormatOption != 0 {
		isGIFModel = true
	}
	setUnsupportedParameters(c, nonEmptyImageParameters(request, isGIFModel))

	if !request.Stream {
		defer startNonstreamKeepalive(c)()
	}
	prompt := request.Prompt
	images := make([][]byte, 0, request.N)
	for index := 0; index < request.N && len(images) < request.N; index++ {
		responseID := fmt.Sprintf("img_%d_%d", time.Now().UnixNano(), index)
		result, accountID, err := runGeneration(
			c.Request.Context(), pool, "", sessionContinue, request.Model, responseID, generationMedia{requireImage: true, aspectRatio: aspectRatio}, gemini.ThinkingLow, ToolBridge{},
			func(client *gemini.Client, _ bool) (string, []gemini.FileData, error) {
				files, err := resolveImageInputs(c.Request.Context(), client, inputs)
				if err != nil {
					return "", nil, err
				}
				return prompt, files, nil
			}, nil, nil,
		)
		c.Set("account_id", accountID)
		if err != nil {
			writeOpenAIError(c, upstreamStatus(err), openAIUpstreamCode(err), err.Error())
			return
		}
		for _, image := range result.Accumulator.Primary().Media {
			if len(images) == request.N {
				break
			}
			if image.Type != gemini.MediaGeneratedImage {
				continue
			}
			data, err := result.Client.FetchMediaContent(c.Request.Context(), image)
			if err != nil {
				writeOpenAIError(c, upstreamStatus(err), "image_download_error", err.Error())
				return
			}
			images = append(images, data)
		}
	}
	if len(images) == 0 {
		writeOpenAIError(c, http.StatusBadGateway, "image_generation_error", "Upstream returned no generated images")
		return
	}
	created := time.Now().Unix()
	if request.Stream {
		event := "image_generation.completed"
		if inputs != nil {
			event = "image_edit.completed"
		}
		setSSEHeaders(c)
		for _, data := range images {
			payload := imageFields(data)
			payload["type"], payload["b64_json"], payload["created_at"] = event, base64.StdEncoding.EncodeToString(data), created
			if err := writeSSEJSON(c.Writer, payload); err != nil {
				return
			}
		}
		return
	}
	data := make([]gin.H, 0, len(images))
	for _, image := range images {
		if request.ResponseFormat == "url" {
			data = append(data, gin.H{"url": fmt.Sprintf("data:%s;base64,%s", http.DetectContentType(image), base64.StdEncoding.EncodeToString(image))})
			continue
		}
		data = append(data, gin.H{"b64_json": base64.StdEncoding.EncodeToString(image)})
	}
	response := imageFields(images[0])
	response["created"], response["data"] = created, data
	c.JSON(http.StatusOK, response)
}

// resolveImageAspectRatio 解析图片请求的 size 与 aspect_ratio，返回传给上游的宽高比；auto 与 1K/2K/4K 按未指定处理，格式无效或两者比例矛盾时返回错误
func resolveImageAspectRatio(rawSize string, rawAspectRatio string) (string, error) {
	size := strings.TrimSpace(rawSize)
	if strings.EqualFold(size, "auto") || imageResolutionTier(size) {
		size = ""
	}
	aspect := strings.TrimSpace(rawAspectRatio)
	if strings.EqualFold(aspect, "auto") {
		aspect = ""
	}
	var sizeRatio float64
	var normalizedSize string
	if size != "" {
		var ok bool
		sizeRatio, normalizedSize, ok = gemini.ParseAspectRatio(size, false)
		if !ok {
			return "", fmt.Errorf("size %q 格式无效，应为 auto 或 宽x高（例如 1024x1024、1536x1024）", rawSize)
		}
	}
	var aspectRatio float64
	var normalizedAspect string
	if aspect != "" {
		var ok bool
		aspectRatio, normalizedAspect, ok = gemini.ParseAspectRatio(aspect, true)
		if !ok {
			return "", fmt.Errorf("aspect_ratio %q 格式无效，应为 宽:高（例如 16:9、9:16、1:1）", rawAspectRatio)
		}
	}
	if normalizedSize != "" && normalizedAspect != "" {
		sizeSnap := gemini.NearestImageAspectRatio(sizeRatio)
		aspectSnap := gemini.NearestImageAspectRatio(aspectRatio)
		if sizeSnap != aspectSnap {
			return "", fmt.Errorf("size %q（对应比例 %s）与 aspect_ratio %q（对应比例 %s）比例矛盾，请只保留一项或使用一致的比例", rawSize, sizeSnap, rawAspectRatio, aspectSnap)
		}
		return normalizedAspect, nil
	}
	if normalizedAspect != "" {
		return normalizedAspect, nil
	}
	return normalizedSize, nil
}

// imageFields 返回生成图片的 output_format 与 size
func imageFields(data []byte) gin.H {
	fields := gin.H{"output_format": strings.TrimPrefix(http.DetectContentType(data), "image/")}
	if width, height := imageSize(data); width > 0 && height > 0 {
		fields["size"] = fmt.Sprintf("%dx%d", width, height)
	}
	return fields
}

func defaultImageModel(pool *balancer.AccountPool) string {
	for _, model := range Catalog(pool) {
		if model.ID == gemini.ImageModelID {
			return gemini.ImageModelID
		}
	}
	return ""
}

func nonEmptyImageParameters(request ImageGenerationRequest, isGIFModel bool) []string {
	var result []string
	if request.Quality != "" {
		result = append(result, "quality")
	}
	if request.Style != "" {
		result = append(result, "style")
	}
	if request.PartialImages != nil {
		result = append(result, "partial_images")
	}
	if request.OutputFormat != "" && !(isGIFModel && strings.EqualFold(strings.TrimSpace(request.OutputFormat), "gif")) {
		result = append(result, "output_format")
	}
	if request.OutputCompression != nil {
		result = append(result, "output_compression")
	}
	if request.FrameCount != nil {
		result = append(result, "frame_count")
	}
	if request.FrameDurationMS != nil {
		result = append(result, "frame_duration_ms")
	}
	if request.Complexity != "" {
		result = append(result, "complexity")
	}
	if request.Background != "" {
		result = append(result, "background")
	}
	if request.User != "" {
		result = append(result, "user")
	}
	if request.InputFidelity != "" {
		result = append(result, "input_fidelity")
	}
	if request.Moderation != "" {
		result = append(result, "moderation")
	}
	return result
}
