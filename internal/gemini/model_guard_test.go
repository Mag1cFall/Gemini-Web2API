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
