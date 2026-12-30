package requestdb

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

func TestContinuationMetadataAndRollups(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "requests.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	base := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	inputs := []struct {
		id     string
		mode   string
		reason string
		bytes  int64
	}{
		{id: "req-new", mode: "new", bytes: 120},
		{id: "req-delta", mode: "delta", bytes: 45},
		{id: "req-branch", mode: "branch", bytes: 80},
		{id: "req-rebuild", mode: "rebuild", reason: "conversation_lost", bytes: 320},
	}
	for index, item := range inputs {
		at := base.Add(time.Duration(index+1) * time.Minute)
		store.Record(logging.RequestInfo{
			ID:               item.id,
			State:            logging.StateCompleted,
			Method:           "POST",
			Path:             "/v1/messages",
			Protocol:         "claude",
			Model:            "gemini-2.5-pro",
			Account:          "acct-1",
			Status:           200,
			StartedAt:        at,
			DurationMS:       100,
			ContinuationMode: item.mode,
			RebuildReason:    item.reason,
			SentPromptBytes:  int(item.bytes),
		}, nil)
	}

	ctx := context.Background()
	page, err := store.Records(ctx, UsageRecordQuery{
		From:  base,
		To:    base.Add(time.Hour),
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("len(page.Items) = %d, want 4", len(page.Items))
	}
	byID := make(map[string]UsageRecord, len(page.Items))
	for _, record := range page.Items {
		byID[record.ID] = record
	}
	if got := byID["req-rebuild"]; got.ContinuationMode != "rebuild" || got.RebuildReason != "conversation_lost" || got.SentPromptBytes != 320 {
		t.Fatalf("unexpected rebuild record: %+v", got)
	}
	if got := byID["req-delta"]; got.ContinuationMode != "delta" || got.SentPromptBytes != 45 {
		t.Fatalf("unexpected delta record: %+v", got)
	}

	report, err := store.Usage(ctx, UsageQuery{
		From:     base,
		To:       base.Add(time.Hour),
		Bucket:   time.Hour,
		Location: time.UTC,
		Stack:    "model",
	})
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if report.Totals.NewRequests != 1 || report.Totals.DeltaRequests != 1 || report.Totals.BranchRequests != 1 || report.Totals.RebuildRequests != 1 {
		t.Fatalf("unexpected continuation totals: %+v", report.Totals)
	}
}
