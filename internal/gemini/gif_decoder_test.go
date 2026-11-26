package gemini

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestDecodeAnimatedGIFSparse60(t *testing.T) {
	rich := make([]any, 60)
	rich[59] = []any{
		[]any{
			[]any{
				[]any{"帮我生成橘猫打滚的GIF"},
				[]any{nil, nil, []any{nil, nil, "models/omni_1p5_gif"}},
				[]any{"http://googleusercontent.com/generated_animated_image/3189649549508844264"},
				nil, nil, nil, nil, nil,
				[]any{"omni_context.pb"},
				[]any{
					[]any{
						nil, 1, "animated_image.gif",
						"https://lh3.googleusercontent.com/gg/FAKE_ANIMATED_GIF_TOKEN",
						nil, nil, nil, nil, nil, nil, nil,
						"image/gif",
						nil, nil, nil,
						[]any{float64(512), float64(288), float64(3231721)},
					},
				},
			},
		},
	}
	candidate := make([]any, 13)
	candidate[0] = "rc_gif001"
	candidate[1] = []any{"你的GIF已准备好！\n\nhttp://googleusercontent.com/generated_animated_image/3189649549508844264"}
	candidate[12] = rich

	decoder := NewFrameDecoder()
	var events []Event
	if err := decoder.decodeMedia(candidate, 0, ConversationSnapshot{CID: "c_1", RID: "r_1"}, func(e Event) error {
		events = append(events, e)
		return nil
	}); err != nil {
		t.Fatalf("decodeMedia failed: %v", err)
	}
	if len(events) != 1 || events[0].Media == nil {
		t.Fatalf("expected 1 media event, got %+v", events)
	}
	media := events[0].Media
	if media.Type != MediaGeneratedImage || media.MIMEType != "image/gif" {
		t.Fatalf("unexpected media type/mime: %+v", media)
	}
	if media.Generator != "models/omni_1p5_gif" {
		t.Fatalf("unexpected generator: %q", media.Generator)
	}
	if !strings.HasSuffix(media.URL, "=s0") {
		t.Fatalf("expected =s0 suffix on GIF URL, got %q", media.URL)
	}
	parsedURL, err := url.Parse(media.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !prepareGeneratedMediaURL(parsedURL) {
		t.Fatal("prepareGeneratedMediaURL rejected GIF URL")
	}
	if strings.Contains(parsedURL.Path, "=s1024-rj") {
		t.Fatalf("prepareGeneratedMediaURL overwrote =s0 with =s1024-rj: %q", parsedURL.String())
	}

	visible, _, _ := visibleContent(candidate, candidate[1].([]any)[0].(string))
	if strings.Contains(visible, "generated_animated_image") {
		t.Fatalf("artifact placeholder not stripped: %q", visible)
	}
	if strings.TrimSpace(visible) != "你的GIF已准备好！" {
		t.Fatalf("unexpected visible text: %q", visible)
	}
}

func TestDecodeTaskImageSparse59(t *testing.T) {
	rich := make([]any, 59)
	rich[58] = []any{
		[]any{
			[]any{
				"[file-tag: bouncing_red_ball.gif]",
				nil,
				[]any{
					nil, float64(1), "bouncing_red_ball.gif",
					"https://lh3.googleusercontent.com/gg/FAKE_TASK_GIF",
					nil, nil, nil, nil, nil, nil, nil,
					"image/gif",
					nil, nil, nil,
					[]any{float64(400), float64(400), float64(136494)},
				},
			},
			[]any{
				"[file-tag: report.pdf]",
				nil,
				[]any{
					nil, float64(2), "report.pdf", nil, nil, nil, nil,
					[]any{"https://contribution.usercontent.google.com/download?c=xxx"},
					nil, nil, nil, "application/pdf",
				},
			},
		},
	}
	candidate := make([]any, 13)
	candidate[0] = "rc_task001"
	candidate[1] = []any{"已完成：\n[file-tag: bouncing_red_ball.gif]\n附件：\n[file-tag: report.pdf]"}
	candidate[12] = rich

	decoder := NewFrameDecoder()
	var events []Event
	if err := decoder.decodeMedia(candidate, 0, ConversationSnapshot{CID: "c_2", RID: "r_2"}, func(e Event) error {
		events = append(events, e)
		return nil
	}); err != nil {
		t.Fatalf("decodeMedia failed: %v", err)
	}
	if len(events) != 1 || events[0].Media == nil {
		t.Fatalf("expected 1 task GIF media event (ignoring PDF), got %+v", events)
	}
	if events[0].Media.FileName != "bouncing_red_ball.gif" || !strings.HasSuffix(events[0].Media.URL, "=s0") {
		t.Fatalf("unexpected task GIF media: %+v", events[0].Media)
	}
	visible, _, _ := visibleContent(candidate, candidate[1].([]any)[0].(string))
	if strings.Contains(visible, "[file-tag: bouncing_red_ball.gif]") {
		t.Fatalf("task GIF tag should be stripped: %q", visible)
	}
	if !strings.Contains(visible, "[file-tag: report.pdf]") {
		t.Fatalf("non-image PDF tag should remain: %q", visible)
	}
}

func TestGIFModelCatalogAndGuard(t *testing.T) {
	var payload []any
	raw := `[1,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[["56fdd199312815e2","Hydrogen",null,null,null,null,null,null,null,null,null,"4 Hydrogen","Fast",null,null,null,null,1]],null,[71,82,140,246,247],null,[[14,248,1,"Aspect ratio","Aspect ratio",null,"Aspect ratio",[[61,248,null,"1:1"],[59,248,null,"9:16"],[60,248,null,"3:4"],[62,248,null,"4:3"],[63,248,null,"16:9"]]],[14,247,1,"Format","Format",null,"Format",[[65,247,null,"Image"],[64,247,null,"GIF"]]]],null,null,null,null,["policy",[[["",1,false,null,"4 Hydrogen","4 Hydrogen","4 Hydrogen",false],null,1,[[1,"Low"]]]]]]`
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatal(err)
	}
	catalog, err := parseModelCatalog(payload)
	if err != nil {
		t.Fatalf("parseModelCatalog failed: %v", err)
	}
	gifModel, err := catalog.Resolve(GIFModelID)
	if err != nil {
		t.Fatalf("gemini-gif not registered: %v", err)
	}
	if gifModel.Feature != FeatureImage || gifModel.FormatOption != 64 {
		t.Fatalf("unexpected gifModel config: %+v", gifModel)
	}
	if slices.Contains(gifModel.Capabilities, "predictLongRunning") {
		t.Fatalf("gemini-gif should not advertise predictLongRunning: %+v", gifModel.Capabilities)
	}
	if !slices.Contains(gifModel.Capabilities, "predict") {
		t.Fatalf("gemini-gif should advertise predict capability: %+v", gifModel.Capabilities)
	}
	choiceDefault := catalog.toolSelection(gifModel.Feature, "", gifModel.FormatOption)
	if choiceDefault == nil || !slices.Equal(choiceDefault.options, []int{64}) {
		t.Fatalf("unexpected default toolSelection for gemini-gif: %+v", choiceDefault)
	}
	choice916 := catalog.toolSelection(gifModel.Feature, "9:16", gifModel.FormatOption)
	if choice916 == nil || !slices.Contains(choice916.options, 64) || !slices.Contains(choice916.options, 59) || choice916.aspectRatio != "9:16" {
		t.Fatalf("unexpected 9:16 toolSelection for gemini-gif: %+v", choice916)
	}
	choice11 := catalog.toolSelection(gifModel.Feature, "1:1", gifModel.FormatOption)
	if choice11 == nil || slices.Contains(choice11.options, 61) || (!slices.Contains(choice11.options, 59) && !slices.Contains(choice11.options, 63)) {
		t.Fatalf("expected 1:1 to snap to 9:16 (59) or 16:9 (63) for gemini-gif: %+v", choice11)
	}

	// 1. Pure text reply must be rejected as retryable ErrUpstreamFailureText
	textGuard := newModelGuard(gifModel, func(Event) error { return nil })
	_ = textGuard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: gifModel.Hash}})
	_ = textGuard.Emit(Event{Kind: EventText, Candidate: 0, Snapshot: "午后的阳光穿过树梢..."})
	if err := textGuard.Emit(Event{Kind: EventDone, FinishReason: FinishStop}); err == nil {
		t.Fatal("expected pure text reply on gemini-gif to fail modelGuard")
	}
	if textGuard.Emitted() {
		t.Fatal("expected textGuard not to flush pure text reply")
	}

	// 2. Static image/jpeg must also be rejected as retryable ErrUpstreamFailureText
	jpegGuard := newModelGuard(gifModel, func(Event) error { return nil })
	_ = jpegGuard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: gifModel.Hash}})
	_ = jpegGuard.Emit(Event{Kind: EventMedia, Candidate: 0, Media: &Media{Type: MediaGeneratedImage, MIMEType: "image/jpeg", URL: "https://lh3.googleusercontent.com/gg/static=s0"}})
	if err := jpegGuard.Emit(Event{Kind: EventDone, FinishReason: FinishStop}); err == nil {
		t.Fatal("expected static image/jpeg on gemini-gif to fail modelGuard")
	}
	if jpegGuard.Emitted() {
		t.Fatal("expected jpegGuard not to flush static JPEG")
	}

	// 3. Animated image/gif succeeds and flushes events
	var emitted []Event
	guard := newModelGuard(gifModel, func(e Event) error {
		emitted = append(emitted, e)
		return nil
	})
	_ = guard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: gifModel.Hash}})
	_ = guard.Emit(Event{Kind: EventMedia, Candidate: 0, Media: &Media{Type: MediaGeneratedImage, MIMEType: "image/gif", URL: "https://lh3.googleusercontent.com/gg/x=s0"}})
	if err := guard.Emit(Event{Kind: EventDone, FinishReason: FinishStop}); err != nil {
		t.Fatalf("modelGuard rejected GIF media: %v", err)
	}
	if err := guard.Complete(); err != nil {
		t.Fatalf("modelGuard Complete failed: %v", err)
	}
	if !guard.Emitted() || len(emitted) == 0 {
		t.Fatal("expected guard to flush events for gemini-gif")
	}
}

func TestNormalizeCookieScopesOSIDToRequestHost(t *testing.T) {
	osid := normalizeCookie(Cookie{Name: "OSID", Value: "v", Domain: ".google.com"}, "gemini.google.com")
	if osid.Domain != "gemini.google.com" {
		t.Fatalf("expected OSID domain gemini.google.com, got %q", osid.Domain)
	}
	secureOSID := normalizeCookie(Cookie{Name: "__Secure-OSID", Value: "v", Domain: ".google.com"}, "gemini.google.com")
	if secureOSID.Domain != "gemini.google.com" {
		t.Fatalf("expected __Secure-OSID domain gemini.google.com, got %q", secureOSID.Domain)
	}
	sid := normalizeCookie(Cookie{Name: "SID", Value: "v", Domain: ".google.com"}, "gemini.google.com")
	if sid.Domain != ".google.com" {
		t.Fatalf("expected SID domain .google.com, got %q", sid.Domain)
	}
}

func TestPromptRequestsGIF(t *testing.T) {
	positives := []string{
		"帮我生成GIF",
		"做个动图",
		"生成动态图",
		"create an animated cat",
	}
	for _, prompt := range positives {
		if !PromptRequestsGIF(prompt) {
			t.Fatalf("expected PromptRequestsGIF(%q) to be true", prompt)
		}
	}
	negatives := []string{
		"写一段Go代码",
		"画一张静态图",
	}
	for _, prompt := range negatives {
		if PromptRequestsGIF(prompt) {
			t.Fatalf("expected PromptRequestsGIF(%q) to be false", prompt)
		}
	}
}

func TestBuildGeneratePayloadGIFFlags(t *testing.T) {
	standardVideo := buildGeneratePayload(GenerateRequest{
		Feature:      FeatureVideo,
		FormatOption: 0,
		tools:        &toolChoice{options: []int{16}, aspectOrder: 1},
	}, "zh-CN", Preferences{}, "req2", "ctx2", false, false)
	videoBox := standardVideo[0].([]any)[9].([]any)[6].([]any)
	if len(videoBox) != 1 {
		t.Fatalf("expected standard video mediaBox len 1, got %v", videoBox)
	}
	if opt, ok := videoBox[0].([]any); !ok || len(opt) != 4 || opt[3] != 1 {
		t.Fatalf("expected standard video opt=[nil nil nil 1], got %v", videoBox[0])
	}

	imageGIF := buildGeneratePayload(GenerateRequest{
		Feature:              FeatureImage,
		FormatOption:         64,
		personalIntelligence: true,
		tools:                &toolChoice{options: []int{64}},
	}, "zh-CN", Preferences{}, "req3", "ctx3", false, false)
	if imageGIF[67] != 0 {
		t.Fatalf("expected Image->GIF inner[67]==0 when personalIntelligence is enabled, got %v", imageGIF[67])
	}
	imageGIFBox := imageGIF[0].([]any)[9].([]any)[6].([]any)
	if len(imageGIFBox) != 11 || imageGIFBox[10] != 3 {
		t.Fatalf("expected Image->GIF mediaBox[10]==3, got %v", imageGIFBox)
	}
	if opt, ok := imageGIFBox[1].([]any); !ok || len(opt) != 3 || opt[1] != nil || opt[2] != 1 {
		t.Fatalf("expected Image->GIF opt=[nil nil 1], got %v", imageGIFBox[1])
	}
}

func TestDecodeVideoBackgroundOverridesEarlyRefusalComplete(t *testing.T) {
	progressPayload := make([]any, 7)
	progressPayload[6] = []any{nil, []any{"video_generation", nil, float64(1)}}

	candidate := make([]any, 9)
	candidate[0] = "rc_refusal01"
	candidate[1] = []any{"我是一个文本 AI，这超出了我的能力范围。"}
	candidate[8] = []any{float64(PhaseComplete)}

	refusalPayload := make([]any, 5)
	refusalPayload[4] = []any{candidate}

	decoder := NewFrameDecoder()
	state := NewConversationState()
	var events []Event
	err := decoder.Decode(func(yield func(streamRecord) error) error {
		for _, rec := range []streamRecord{
			{payload: progressPayload},
			{payload: refusalPayload},
			{end: true},
		} {
			if err := yield(rec); err != nil {
				return err
			}
		}
		return nil
	}, state, func(e Event) error {
		events = append(events, e)
		return nil
	})
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	if !decoder.background {
		t.Fatal("expected decoder.background=true so awaitTurn polls hNvQHb despite early refusal text")
	}
	for _, ev := range events {
		if ev.Kind == EventDone {
			t.Fatalf("unexpected premature EventDone while waiting for video_generation background media: %+v", events)
		}
	}
}

func testDecodeProtoBytesFields(t *testing.T, data []byte) map[protowire.Number][]byte {
	t.Helper()
	fields := make(map[protowire.Number][]byte)
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			t.Fatalf("ConsumeTag failed: %d", n)
		}
		data = data[n:]
		if typ == protowire.BytesType {
			val, m := protowire.ConsumeBytes(data)
			if m < 0 {
				t.Fatalf("ConsumeBytes failed for field %d: %d", num, m)
			}
			fields[num] = val
			data = data[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, data)
		if m < 0 {
			t.Fatalf("ConsumeFieldValue failed for field %d: %d", num, m)
		}
		data = data[m:]
	}
	return fields
}

func TestGeneratePayloadCapabilitiesAndModelHeaderTimezone(t *testing.T) {
	inner := buildGeneratePayload(GenerateRequest{
		Feature:      FeatureImage,
		FormatOption: 64,
		tools:        &toolChoice{options: []int{64}},
	}, "zh-CN", Preferences{}, "req-cap", "ctx-cap", false, false)

	cap15, ok := inner[15].([]any)
	if !ok || len(cap15) != 7 || !slices.Equal(cap15[6].([]int), []int{539}) {
		t.Fatalf("unexpected inner[15]: %#v", inner[15])
	}
	cap30, ok := inner[30].([]int)
	if !ok || !slices.Equal(cap30, []int{4, 27, 28, 16, 19, 12}) {
		t.Fatalf("unexpected inner[30]: %#v", inner[30])
	}

	innerFields := testDecodeProtoBytesFields(t, encodeJSPB(inner))
	if got := hex.EncodeToString(innerFields[16]); got != "3a029b04" {
		t.Fatalf("expected encoded inner[15] (f16) = 3a029b04, got %s", got)
	}
	if got := hex.EncodeToString(innerFields[31]); got != "041b1c10130c" {
		t.Fatalf("expected encoded inner[30] (f31) = 041b1c10130c, got %s", got)
	}

	plainHeader := buildModelHeader(clientFeatures, Model{Hash: "56fdd199312815e2", Mode: 1}, "zh-CN", 0, 2, ThinkingLow, "cid-1", "bl-1", nil)
	plainFields := testDecodeProtoBytesFields(t, plainHeader)
	if got := string(plainFields[28]); got != hostTimezone {
		t.Fatalf("expected modelHeader f28=%q without variant, got %q", hostTimezone, got)
	}
	if _, hasVariant := plainFields[25]; hasVariant {
		t.Fatalf("unexpected variant f25 in plain header: %q", plainFields[25])
	}

	variantHeader := buildModelHeader(clientFeatures, Model{Hash: "test-variant", Mode: 1, Variant: "test-variant"}, "zh-CN", 0, 2, ThinkingLow, "cid-2", "bl-2", nil)
	variantFields := testDecodeProtoBytesFields(t, variantHeader)
	if got := string(variantFields[25]); got != "test-variant" {
		t.Fatalf("expected modelHeader f25=%q, got %q", "test-variant", got)
	}
	if got := string(variantFields[28]); got != hostTimezone {
		t.Fatalf("expected modelHeader f28=%q with variant, got %q", hostTimezone, got)
	}
}

func TestBinaryChannelEncodeAndDecode(t *testing.T) {
	if got := base64.StdEncoding.EncodeToString(encodeJSPB(channelEndMessage)); got != "IgIIAQ==" {
		t.Fatalf("expected channelEndMessage == IgIIAQ==, got %s", got)
	}

	payload := buildGeneratePayload(GenerateRequest{
		Feature:      FeatureImage,
		FormatOption: 64,
		Files: []FileData{
			{URL: "https://example.com/a.png", FileName: "a.png", MimeType: "image/png"},
			{URL: "https://example.com/b.png", FileName: "b.png", MimeType: "image/png"},
		},
		tools: &toolChoice{options: []int{64}},
	}, "zh-CN", Preferences{}, "req-bin", "ctx-bin", false, false)

	jsonEncoded, err := pageJSON(payload[0])
	if err != nil {
		t.Fatalf("pageJSON failed: %v", err)
	}
	if !strings.Contains(jsonEncoded, `"a.png"`) || !strings.Contains(jsonEncoded, `"b.png"`) {
		t.Fatalf("unexpected JSON serialization of repeatedMessages attachments: %s", jsonEncoded)
	}
	msgBytes := encodeJSPB(payload[0].([]any))
	msgFields, ok := parseProtoFields(msgBytes)
	if !ok {
		t.Fatal("failed to parse encoded message[0]")
	}
	attachmentTags := 0
	for _, f := range msgFields {
		if f.num == 4 && f.typ == protowire.BytesType {
			attachmentTags++
		}
	}
	if attachmentTags != 2 {
		t.Fatalf("expected 2 repeated field-4 attachment tags, got %d", attachmentTags)
	}

	ch := &channel{binaryProto: true}
	root := make([]any, 40)
	root[1] = []any{"c_bin12345", "r_bin12345"}
	root[4] = repeatedMessages{
		[]any{"rc_bin01", []any{"你好，正在处理"}, nil, nil, nil, nil, nil, nil, []any{int(PhaseComplete)}},
	}
	root[6] = []any{nil, []any{"video_generation", nil, 1}}
	root[20] = []any{"ctrl_tok_1"}
	root[25] = channelCommitted
	root[37] = []any{3}
	root[39] = "56fdd199312815e2"
	rootBytes := encodeJSPB(root)

	var inner4 []byte
	inner4 = protowire.AppendBytes(protowire.AppendTag(inner4, 4, protowire.BytesType), rootBytes)
	var item4 []byte
	item4 = protowire.AppendBytes(protowire.AppendTag(item4, 4, protowire.BytesType), inner4)
	var item1 []byte
	item1 = protowire.AppendBytes(protowire.AppendTag(item1, 1, protowire.BytesType), item4)
	var list2 []byte
	list2 = protowire.AppendBytes(protowire.AppendTag(list2, 7, protowire.BytesType), item1)
	var rne []byte
	rne = protowire.AppendBytes(protowire.AppendTag(rne, 2, protowire.BytesType), list2)

	ch.ended = true
	decoder := NewFrameDecoder()
	state := NewConversationState()
	heartbeats := 0
	decoder.heartbeat = func() { heartbeats++ }

	var records []streamRecord
	done, err := ch.handleBinaryFrame(context.Background(), rne, func(rec streamRecord) error {
		records = append(records, rec)
		return nil
	})
	if err != nil || done {
		t.Fatalf("unexpected handleBinaryFrame result done=%v err=%v", done, err)
	}
	endDone, err := ch.handleBinaryFrame(context.Background(), encodeJSPB(channelEndMessage), func(rec streamRecord) error {
		records = append(records, rec)
		return nil
	})
	if err != nil || !endDone {
		t.Fatalf("expected end frame to mark done=true, got done=%v err=%v", endDone, err)
	}
	err = decoder.Decode(func(yield func(streamRecord) error) error {
		for _, rec := range records {
			if err := yield(rec); err != nil {
				return err
			}
		}
		return nil
	}, state, func(Event) error { return nil })
	if err != nil {
		t.Fatalf("FrameDecoder.Decode failed: %v", err)
	}
	if !decoder.background || !decoder.videoBackground {
		t.Fatalf("expected background=true videoBackground=true, got %v/%v", decoder.background, decoder.videoBackground)
	}
	if heartbeats != 1 {
		t.Fatalf("expected 1 heartbeat, got %d", heartbeats)
	}
	snap := state.Snapshot()
	if snap.CID != "c_bin12345" || snap.RID != "r_bin12345" || snap.RCID != "rc_bin01" {
		t.Fatalf("unexpected decoded snapshot: %+v", snap)
	}
	if decoder.metadata.ModelHash != "56fdd199312815e2" || decoder.metadata.ControlToken != "ctrl_tok_1" {
		t.Fatalf("unexpected decoded metadata: %+v", decoder.metadata)
	}

	var bardVal []byte
	bardVal = protowire.AppendVarint(protowire.AppendTag(bardVal, 1, protowire.VarintType), 1037)
	var anyMsg []byte
	anyMsg = protowire.AppendString(protowire.AppendTag(anyMsg, 1, protowire.BytesType), "type.googleapis.com/BardErrorInfo")
	anyMsg = protowire.AppendBytes(protowire.AppendTag(anyMsg, 2, protowire.BytesType), bardVal)
	var status1037 []byte
	status1037 = protowire.AppendVarint(protowire.AppendTag(status1037, 1, protowire.VarintType), 8)
	status1037 = protowire.AppendBytes(protowire.AppendTag(status1037, 3, protowire.BytesType), anyMsg)
	rec1037 := channelBinaryStatus(base64.StdEncoding.EncodeToString(status1037))
	if rec1037.bardCode != 1037 {
		t.Fatalf("expected bardCode 1037, got %+v", rec1037)
	}

	var status16 []byte
	status16 = protowire.AppendVarint(protowire.AppendTag(status16, 1, protowire.VarintType), 16)
	status16 = protowire.AppendString(protowire.AppendTag(status16, 2, protowire.BytesType), "unauthenticated")
	rec16 := channelBinaryStatus(base64.StdEncoding.EncodeToString(status16))
	if !errors.Is(rec16.err, ErrSignedOut) {
		t.Fatalf("expected ErrSignedOut for status 16, got %+v", rec16)
	}
}

func TestBinaryChannelRealCapturedFrames(t *testing.T) {
	wrapRealRoot := func(rootBytes []byte) []byte {
		var inner4 []byte
		inner4 = protowire.AppendBytes(protowire.AppendTag(inner4, 4, protowire.BytesType), rootBytes)
		var item4 []byte
		item4 = protowire.AppendBytes(protowire.AppendTag(item4, 4, protowire.BytesType), inner4)
		var item1 []byte
		item1 = protowire.AppendBytes(protowire.AppendTag(item1, 1, protowire.BytesType), item4)
		var list7 []byte
		list7 = protowire.AppendBytes(protowire.AppendTag(list7, 7, protowire.BytesType), item1)
		var rne []byte
		return protowire.AppendBytes(protowire.AppendTag(rne, 2, protowire.BytesType), list7)
	}

	root4 := make([]any, 21)
	root4[1] = []any{"c_edd36f8859655f22", "r_ab1f45ca0916648a"}
	root4[20] = []any{"+7AK5IoUcByB5ESkBF4i_vm7qCwkbjDO71BU70L9FKGY"}
	root5 := make([]any, 7)
	root5[1] = []any{"c_edd36f8859655f22", "r_ab1f45ca0916648a"}
	root5[6] = []any{"正在生成GIF，这可能需要几分钟时间，请稍后回来查看完成状态。", []any{"video_generation", nil, 1}}

	framesB64 := []string{
		"CgA=",
		"EkwIATpICkYIABImCiRhNDE1YzlmZC1lZmQ4LTQzNzctODYzZC0xODE5OTk1ZTA0ZWUiGiIYEhYKEmNfZWRkMzZmODg1OTY1NWYyMhIA",
		base64.StdEncoding.EncodeToString(wrapRealRoot(encodeJSPB(root4))),
		base64.StdEncoding.EncodeToString(wrapRealRoot(encodeJSPB(root5))),
		"EmIIBDpeClwIABIUChJyX2FiMWY0NWNhMDkxNjY0OGEiQiJAEigKEmNfZWRkMzZmODg1OTY1NWYyMhIScl9hYjFmNDVjYTA5MTY2NDhhWhQKEuiNieWcsOS4iueahOapmOeMqw==",
		"Ek8IBTpLCkkIABIUChJyX2FiMWY0NWNhMDkxNjY0OGEiLyItEigKEmNfZWRkMzZmODg1OTY1NWYyMhIScl9hYjFmNDVjYTA5MTY2NDhhogMA",
		"IgA=",
	}

	ch := &channel{binaryProto: true, ended: true}
	var records []streamRecord
	doneSeen := false
	for _, b64 := range framesB64 {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("decode b64: %v", err)
		}
		done, err := ch.handleBinaryFrame(context.Background(), raw, func(rec streamRecord) error {
			records = append(records, rec)
			return nil
		})
		if err != nil {
			t.Fatalf("handleBinaryFrame err: %v", err)
		}
		if done {
			doneSeen = true
		}
	}
	if !doneSeen {
		t.Fatal("expected IgA= frame to mark done=true")
	}

	decoder := NewFrameDecoder()
	state := NewConversationState()
	if err := decoder.Decode(func(yield func(streamRecord) error) error {
		for _, rec := range records {
			if err := yield(rec); err != nil {
				return err
			}
		}
		return nil
	}, state, func(Event) error { return nil }); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	if !decoder.background || !decoder.videoBackground {
		t.Fatalf("expected background=true videoBackground=true, got %v/%v", decoder.background, decoder.videoBackground)
	}
	snap := state.Snapshot()
	if snap.CID != "c_edd36f8859655f22" || snap.RID != "r_ab1f45ca0916648a" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if decoder.metadata.Title != "草地上的橘猫" {
		t.Fatalf("unexpected metadata title: %q", decoder.metadata.Title)
	}
}
