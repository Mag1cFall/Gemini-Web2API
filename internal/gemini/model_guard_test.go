package gemini

import (
	"errors"
	"testing"
	"time"
)

func TestParseVideoResetTimeFormats(t *testing.T) {
	loc := time.FixedZone("UTC+7", 7*3600)
	now := time.Date(2026, time.December, 9, 13, 56, 0, 0, loc)

	cases := []struct {
		name string
		text string
		want time.Time
	}{
		{
			name: "relative_minutes",
			text: "Try again in 25 minutes.",
			want: now.Add(25 * time.Minute),
		},
		{
			name: "en_month_day_12h",
			text: "Limit reached. You can keep chatting until your limit resets on Dec 9 at 4:08 PM.",
			want: time.Date(2026, time.December, 9, 16, 8, 0, 0, loc),
		},
		{
			name: "en_month_day_24h",
			text: "Limit reached. You can keep chatting until your limit resets on Dec 9 at 16:08.",
			want: time.Date(2026, time.December, 9, 16, 8, 0, 0, loc),
		},
		{
			name: "en_day_month_24h",
			text: "You can keep chatting until your limit resets on 9 Dec at 16:04.",
			want: time.Date(2026, time.December, 9, 16, 4, 0, 0, loc),
		},
		{
			name: "vi_day_month_mixed_en",
			text: "Limit reached. You can keep chatting until your limit resets on 9 thg 12 at 16:04.",
			want: time.Date(2026, time.December, 9, 16, 4, 0, 0, loc),
		},
		{
			name: "vi_day_month_luc",
			text: "Hạn mức sẽ được đặt lại vào 9 thg 12 lúc 16:12.",
			want: time.Date(2026, time.December, 9, 16, 12, 0, 0, loc),
		},
		{
			name: "vi_time_before_date",
			text: "Hạn mức được đặt lại vào 17:31 ngày 9 thg 12.",
			want: time.Date(2026, time.December, 9, 17, 31, 0, 0, loc),
		},
		{
			name: "cjk_month_day_24h",
			text: "额度将于 12月9日 16:04 重置。",
			want: time.Date(2026, time.December, 9, 16, 4, 0, 0, loc),
		},
		{
			name: "cjk_month_day_pm",
			text: "额度将于 12月9日 下午4:04 重置。",
			want: time.Date(2026, time.December, 9, 16, 4, 0, 0, loc),
		},
		{
			name: "standalone_24h_same_day",
			text: "Limit resets at 16:04.",
			want: time.Date(2026, time.December, 9, 16, 4, 0, 0, loc),
		},
		{
			name: "standalone_24h_next_day",
			text: "Limit resets until 09:30.",
			want: time.Date(2026, time.December, 10, 9, 30, 0, 0, loc),
		},
		{
			name: "past_explicit_date_not_wrapped",
			text: "You can keep chatting until your limit resets on 8 thg 12 at 21:34.",
			want: time.Time{},
		},
		{
			name: "high_demand_without_reset",
			text: "Model is in high demand right now. This didn't count toward your limit.",
			want: time.Time{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseVideoResetTime(now, tc.text)
			if !got.Equal(tc.want) {
				t.Fatalf("parseVideoResetTime(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}

	// Year rollover: Dec 31 -> Jan 1
	dec31 := time.Date(2026, time.December, 31, 23, 30, 0, 0, loc)
	wantJan1 := time.Date(2027, time.January, 1, 1, 15, 0, 0, loc)
	if got := parseVideoResetTime(dec31, "Limit resets on 1 thg 1 at 01:15."); !got.Equal(wantJan1) {
		t.Fatalf("year rollover got %v, want %v", got, wantJan1)
	}
}

func TestModelMismatchErrorResetAt(t *testing.T) {
	expected := Model{ID: "gemini-test", Hash: "expected-hash"}
	err := modelMismatchError(expected, EventMetadataData{
		ModelName:   "Auto",
		ModelHash:   "fallback-hash",
		LimitNotice: "Limit reached. Try again in 90 minutes.",
	})
	if !errors.Is(err, ErrModelMismatch) {
		t.Fatalf("expected errors.Is(err, ErrModelMismatch) to be true")
	}
	reset := ModelMismatchReset(err)
	if reset.IsZero() {
		t.Fatalf("expected non-zero ModelMismatchReset")
	}
	if d := time.Until(reset); d < 89*time.Minute || d > 91*time.Minute {
		t.Fatalf("unexpected reset duration: %v", d)
	}

	plain := modelMismatchError(expected, EventMetadataData{
		ModelName:   "Auto",
		ModelHash:   "fallback-hash",
		LimitNotice: "High demand right now.",
	})
	if !errors.Is(plain, ErrModelMismatch) {
		t.Fatalf("expected errors.Is(plain, ErrModelMismatch) to be true")
	}
	if got := ModelMismatchReset(plain); !got.IsZero() {
		t.Fatalf("expected zero reset when notice has no timestamp, got %v", got)
	}
	if !IsHighDemandModelMismatch(plain) {
		t.Fatalf("expected IsHighDemandModelMismatch(plain) to be true")
	}
	if IsHighDemandModelMismatch(err) {
		t.Fatalf("expected IsHighDemandModelMismatch(quota err) to be false")
	}

	zhHighDemand := modelMismatchError(expected, EventMetadataData{
		ModelName:   "4 Hydrogen",
		ModelHash:   "fallback-hash",
		LimitNotice: "Neon目前处于用量高峰期 提供此回答时使用了其他模型，不占用你的用量限额。",
	})
	if !errors.Is(zhHighDemand, ErrModelMismatch) || !IsHighDemandModelMismatch(zhHighDemand) {
		t.Fatalf("expected zhHighDemand to match high-demand model mismatch")
	}
	if !ModelMismatchReset(zhHighDemand).IsZero() {
		t.Fatalf("expected zero reset for zhHighDemand")
	}
}

func TestModelGuardChecksDelayedModelNameAfterMatchingHash(t *testing.T) {
	expected := Model{ID: "gemini-4-neon", Hash: "h-neon", Mode: 4, ServedNames: []string{"4 Neon"}}
	var emitted []Event
	guard := newModelGuard(expected, func(e Event) error {
		emitted = append(emitted, e)
		return nil
	})
	if err := guard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "h-neon"}}); err != nil {
		t.Fatalf("first matching hash frame should not fail: %v", err)
	}
	err := guard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "h-neon", ModelName: "4 Hydrogen"}})
	if !errors.Is(err, ErrModelMismatch) {
		t.Fatalf("expected ErrModelMismatch on delayed mismatched model name, got %v (emitted=%d)", err, len(emitted))
	}
	if guard.Emitted() {
		t.Fatalf("expected no events emitted before model name validation, emitted=%d", len(emitted))
	}

	// 验证上游全程只发匹配 hash、不发型号名时正常结束不报 502
	var hashOnlyEmitted []Event
	hashOnly := newModelGuard(expected, func(e Event) error {
		hashOnlyEmitted = append(hashOnlyEmitted, e)
		return nil
	})
	if err := hashOnly.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "h-neon"}}); err != nil {
		t.Fatal(err)
	}
	if err := hashOnly.Emit(Event{Kind: EventText, Operation: SnapshotAppend, Delta: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := hashOnly.Emit(Event{Kind: EventDone, FinishReason: FinishStop}); err != nil {
		t.Fatal(err)
	}
	if err := hashOnly.Complete(); err != nil {
		t.Fatalf("hash-only response should complete without 502: %v", err)
	}
	if len(hashOnlyEmitted) != 3 {
		t.Fatalf("expected all 3 events flushed on Done, got %d", len(hashOnlyEmitted))
	}

	// 验证变体模型第一帧只有 hash 时不误报，第二帧补正确型号名通过
	variant := Model{ID: "gemini-4-neon-var", Hash: "default-hash", Variant: "var-key", Mode: 4, ServedNames: []string{"4 Neon"}}
	var varEmitted []Event
	varGuard := newModelGuard(variant, func(e Event) error {
		varEmitted = append(varEmitted, e)
		return nil
	})
	if err := varGuard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "default-hash"}}); err != nil {
		t.Fatalf("variant first hash-only frame should wait for name, got %v", err)
	}
	if err := varGuard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "default-hash", ModelName: "4 Neon High"}}); err != nil {
		t.Fatalf("variant delayed matching name should pass, got %v", err)
	}
	if err := varGuard.Complete(); err != nil {
		t.Fatalf("variant complete failed: %v", err)
	}
	if len(varEmitted) != 2 {
		t.Fatalf("expected 2 emitted events for variant, got %d", len(varEmitted))
	}

	// 验证 autoMode 第一帧只有 hash 即立即放行
	auto := Model{ID: "gemini-auto", Hash: "h-auto", Mode: autoMode}
	var autoEmitted []Event
	autoGuard := newModelGuard(auto, func(e Event) error {
		autoEmitted = append(autoEmitted, e)
		return nil
	})
	if err := autoGuard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "h-auto"}}); err != nil {
		t.Fatal(err)
	}
	if len(autoEmitted) != 1 {
		t.Fatalf("autoMode should flush immediately after matching hash, got %d", len(autoEmitted))
	}

	// 验证媒体模型切换时 isMediaGeneratorModel 放行
	var mediaEmitted []Event
	mediaGuard := newModelGuard(expected, func(e Event) error {
		mediaEmitted = append(mediaEmitted, e)
		return nil
	})
	if err := mediaGuard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "h-neon"}}); err != nil {
		t.Fatal(err)
	}
	if err := mediaGuard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "h-neon", ModelName: "Nano Banana 2"}}); err != nil {
		t.Fatalf("media generator switch should pass, got %v", err)
	}
	if len(mediaEmitted) != 2 {
		t.Fatalf("expected media switch events flushed, got %d", len(mediaEmitted))
	}

	// 验证临时对话模型只核对型号名
	temp := Model{ID: "gemini-3.5-flash-lite", Mode: autoMode, TemporaryChat: true, ServedNames: []string{"3.5 Flash-Lite"}}
	tempGuard := newModelGuard(temp, func(e Event) error { return nil })
	if err := tempGuard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "any-hash", ModelName: "Other Model"}}); !errors.Is(err, ErrModelMismatch) {
		t.Fatalf("temporary chat mismatch should fail, got %v", err)
	}
}
