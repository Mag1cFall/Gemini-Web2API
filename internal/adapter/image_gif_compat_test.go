package adapter

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
)

func TestResolveImageAspectRatioAndTiers(t *testing.T) {
	cases := []struct {
		size   string
		aspect string
		want   string
		err    bool
	}{
		{"auto", "", "", false},
		{"1K", "", "", false},
		{"2k", "", "", false},
		{"4K", "16:9", "16:9", false},
		{"1024x1024", "", "1:1", false},
		{"1536x1024", "", "3:2", false},
		{"1024x1024", "1:1", "1:1", false},
		{"1024x1024", "16:9", "", true},
		{"invalid", "", "", true},
	}
	for _, tc := range cases {
		got, err := resolveImageAspectRatio(tc.size, tc.aspect)
		if (err != nil) != tc.err {
			t.Fatalf("resolveImageAspectRatio(%q, %q) err=%v wantErr=%v", tc.size, tc.aspect, err, tc.err)
		}
		if !tc.err && got != tc.want {
			t.Fatalf("resolveImageAspectRatio(%q, %q) = %q want %q", tc.size, tc.aspect, got, tc.want)
		}
	}
}

func TestNonEmptyImageParametersForGIFModel(t *testing.T) {
	fc, fd := 9, 200
	req := ImageGenerationRequest{
		OutputFormat:    "gif",
		FrameCount:      &fc,
		FrameDurationMS: &fd,
		Complexity:      "medium",
		Quality:         "high",
	}
	gotGIF := nonEmptyImageParameters(req, true)
	if slices.Contains(gotGIF, "output_format") {
		t.Fatalf("expected output_format=gif to be supported on gif model, got %v", gotGIF)
	}
	for _, want := range []string{"frame_count", "frame_duration_ms", "complexity", "quality"} {
		if !slices.Contains(gotGIF, want) {
			t.Fatalf("expected %q in unsupported list %v", want, gotGIF)
		}
	}
	gotStatic := nonEmptyImageParameters(req, false)
	if !slices.Contains(gotStatic, "output_format") {
		t.Fatalf("expected output_format on non-gif model, got %v", gotStatic)
	}
}

func TestParseAndResolveJSONImageInputsMultiImage(t *testing.T) {
	tinyPNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
	b64PNG := base64.StdEncoding.EncodeToString(tinyPNG)
	dataURI := "data:image/png;base64," + b64PNG

	specs, err := parseJSONImageInputs(
		json.RawMessage(`"`+dataURI+`"`),
		json.RawMessage(`["`+b64PNG+`", {"image_url": "`+dataURI+`"}, {"image_url": {"url": "`+dataURI+`"}}, {"file_id": "file_123"}]`),
		json.RawMessage(`{"b64_json": "`+b64PNG+`"}`),
	)
	if err != nil {
		t.Fatalf("parseJSONImageInputs failed: %v", err)
	}
	if len(specs) != 6 {
		t.Fatalf("expected 6 parsed inputs, got %d: %+v", len(specs), specs)
	}

	// Verify base64 / data URI items resolve cleanly without store/network
	files, err := resolveImageInputs(t.Context(), nil, []imageInputSpec{specs[0], specs[1], specs[2], specs[3], specs[5]})
	if err != nil {
		t.Fatalf("resolveImageInputs failed: %v", err)
	}
	if len(files) != 5 {
		t.Fatalf("expected 5 resolved files, got %d", len(files))
	}
	for i, f := range files {
		if !bytes.Equal(f.Data, tinyPNG) {
			t.Fatalf("file[%d] data mismatch: got %x want %x", i, f.Data, tinyPNG)
		}
	}
}

func TestCollectMultipartImageInputsMergesAllFields(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, field := range []string{"image", "image[]", "images", "images[]", "markup"} {
		part, err := writer.CreateFormFile(field, field+".png")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write([]byte("pngdata-" + field))
	}
	_ = writer.WriteField("image", "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7")
	_ = writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if err := req.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	defer req.MultipartForm.RemoveAll()

	inputs, err := collectMultipartImageInputs(req.MultipartForm)
	if err != nil {
		t.Fatalf("collectMultipartImageInputs failed: %v", err)
	}
	if len(inputs) != 6 {
		t.Fatalf("expected 6 merged inputs across file and text fields, got %d", len(inputs))
	}
}

func TestImageEditHandlerValidationJSONAndLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pool := balancer.NewAccountPool(0, 0)

	// Missing image on JSON edits returns 400
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewBufferString(`{"model":"gemini-gif","prompt":"animate this","output_format":"gif"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	ImageEditHandler(pool)(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing JSON image, got %d: %s", w.Code, w.Body.String())
	}

	// Over 10 images returns 400 (validates multi-image limit check rather than multipart rejection)
	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewBufferString(`{"model":"gemini-gif","prompt":"animate","images":["a","b","c","d","e","f","g","h","i","j","k"]}`))
	c2.Request.Header.Set("Content-Type", "application/json")
	ImageEditHandler(pool)(c2)
	if w2.Code != http.StatusBadRequest || !bytes.Contains(w2.Body.Bytes(), []byte("at most 10 input images")) {
		t.Fatalf("expected 400 max 10 images error, got %d: %s", w2.Code, w2.Body.String())
	}
}

func TestGeminiToolBridgeResponseModalitiesAndImageConfig(t *testing.T) {
	raw, err := geminiCamelKeys([]byte(`{
		"contents": [{"role": "user", "parts": [{"text": "draw a bee"}]}],
		"generation_config": {
			"response_modalities": ["image"],
			"response_mime_type": "image/gif",
			"image_config": {
				"aspect_ratio": "1024x1024",
				"output_mime_type": "image/gif"
			}
		}
	}`))
	if err != nil {
		t.Fatalf("geminiCamelKeys failed: %v", err)
	}
	var req GeminiGenerateContentRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	bridge, unsupported, err := geminiToolBridge(req)
	if err != nil {
		t.Fatalf("geminiToolBridge failed: %v", err)
	}
	if !bridge.ImageOnly {
		t.Fatal("expected ImageOnly=true for responseModalities=[image]")
	}
	if bridge.AspectRatio != "1:1" {
		t.Fatalf("expected AspectRatio 1:1, got %q", bridge.AspectRatio)
	}
	if len(bridge.JSONSchema) != 0 {
		t.Fatalf("expected empty JSONSchema for responseMimeType=image/gif, got %s", bridge.JSONSchema)
	}
	if len(unsupported) != 0 {
		t.Fatalf("expected zero unsupported params, got %v", unsupported)
	}

	// buildGeminiResponse strips leading text when ImageOnly=true and a generated GIF is present
	acc := NewEventAccumulator()
	acc.Usage = &gemini.Usage{}
	acc.candidate(0).Text = "你的 GIF 已准备就绪！"
	acc.candidate(0).Media = []gemini.Media{{Type: gemini.MediaGeneratedImage, MIMEType: "image/gif", URL: "data:image/gif;base64,R0lGODlh"}}
	resp, err := buildGeminiResponse(generationResult{Accumulator: acc, Model: "gemini-gif", ResponseID: "resp_1"}, bridge, false)
	if err != nil {
		t.Fatalf("buildGeminiResponse failed: %v", err)
	}
	parts := resp["candidates"].([]gin.H)[0]["content"].(gin.H)["parts"].([]gin.H)
	if len(parts) != 1 || parts[0]["inlineData"] == nil {
		t.Fatalf("expected only inlineData part when ImageOnly=true, got %+v", parts)
	}

	// Text+Image preserves text part
	bridgeBoth := bridge
	bridgeBoth.ImageOnly = false
	respBoth, err := buildGeminiResponse(generationResult{Accumulator: acc, Model: "gemini-gif", ResponseID: "resp_2"}, bridgeBoth, false)
	if err != nil {
		t.Fatalf("buildGeminiResponse failed: %v", err)
	}
	partsBoth := respBoth["candidates"].([]gin.H)[0]["content"].(gin.H)["parts"].([]gin.H)
	if len(partsBoth) != 2 {
		t.Fatalf("expected text + inlineData parts when ImageOnly=false, got %+v", partsBoth)
	}
}

func TestGeminiPredictParsingAndMultiImage(t *testing.T) {
	raw, err := geminiCamelKeys([]byte(`{
		"instances": [{
			"prompt": "merge and animate",
			"image": {"bytes_base64_encoded": "AAAA", "mime_type": "image/png"},
			"images": [{"uri": "https://example.com/a.jpg"}],
			"reference_images": [
				{"reference_image": {"bytes_base64_encoded": "BBBB", "mime_type": "image/jpeg"}},
				{"bytes_base64_encoded": "CCCC", "mime_type": "image/webp"}
			]
		}],
		"parameters": {
			"sample_count": 2,
			"aspect_ratio": "1536x1024",
			"output_options": {"mime_type": "image/gif"}
		}
	}`))
	if err != nil {
		t.Fatalf("geminiCamelKeys failed: %v", err)
	}
	var req geminiPredictRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal predict request failed: %v", err)
	}
	media := collectPredictMedia(req.Instances[0])
	if len(media) != 4 {
		t.Fatalf("expected 4 predict media items, got %d: %+v", len(media), media)
	}
	count, ratio, unsupported, err := parsePredictParameters(req.Parameters)
	if err != nil {
		t.Fatalf("parsePredictParameters failed: %v", err)
	}
	if count != 2 || ratio != "3:2" || len(unsupported) != 0 {
		t.Fatalf("unexpected predict params: count=%d ratio=%q unsupported=%v", count, ratio, unsupported)
	}
	if _, _, _, err := parsePredictParameters(map[string]json.RawMessage{"sampleCount": json.RawMessage(`5`)}); err == nil {
		t.Fatal("expected error for sampleCount=5")
	}
}

func TestChatImageAspectRatioAndResponsesOutputFormat(t *testing.T) {
	req := ChatRequest{
		ImageConfig: &ChatImageConfig{AspectRatio: "16:9", ImageSize: "2K"},
		Size:        "1K",
	}
	if got := chatImageAspectRatio(req); got != "16:9" {
		t.Fatalf("expected 16:9, got %q", got)
	}
	if got := chatImageAspectRatio(ChatRequest{Size: "2K"}); got != "" {
		t.Fatalf("expected empty ratio for tier 2K, got %q", got)
	}

	out := CandidateOutput{
		Media: []gemini.Media{{Type: gemini.MediaGeneratedImage, URL: "data:image/gif;base64,R0lGODlh"}},
	}
	items := responseImageGenerationItems(out, "resp_x")
	if len(items) != 1 || items[0]["output_format"] != "gif" {
		t.Fatalf("expected output_format=gif in image_generation_call item, got %+v", items)
	}
}
