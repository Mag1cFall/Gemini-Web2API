package requestdb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

func TestAPIKeyDimensionSeparatesSameSuffixKeysWithoutPlaintext(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "requests.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	devKey, prodKey := "dev-1234", "prod-1234"
	devID, devMask := logging.APIKeyID(devKey), logging.MaskAPIKey(devKey)
	prodID, prodMask := logging.APIKeyID(prodKey), logging.MaskAPIKey(prodKey)
	if devID == prodID {
		t.Fatalf("expected distinct IDs for %q and %q", devKey, prodKey)
	}
	if devMask != "••••1234" || prodMask != "••••1234" {
		t.Fatalf("masks = (%q, %q), want ••••1234", devMask, prodMask)
	}

	// 放在前一天同一整点内，确保同时覆盖 hours 与 days 汇总路径
	base := time.Now().UTC().Truncate(24 * time.Hour).Add(-24*time.Hour + 2*time.Hour + 10*time.Minute)
	record := func(id, keyID, mask string, offset time.Duration) {
		store.Record(logging.RequestInfo{
			ID:         id,
			State:      logging.StateCompleted,
			Protocol:   "chat",
			Method:     "POST",
			Path:       "/v1/chat/completions",
			Model:      "gemini-4-hydrogen",
			Account:    "acc-1",
			APIKey:     keyID,
			APIKeyMask: mask,
			Status:     200,
			StartedAt:  base.Add(offset),
			DurationMS: 100,
		}, nil)
	}
	record("r-dev-1", devID, devMask, 0)
	record("r-prod-1", prodID, prodMask, time.Minute)
	record("r-prod-2", prodID, prodMask, 2*time.Minute)

	from := base.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	to := base.Truncate(24 * time.Hour).Add(48 * time.Hour)

	report, err := store.Usage(context.Background(), UsageQuery{
		From: from, To: to, Bucket: 24 * time.Hour, Location: time.UTC, Stack: "api_key",
	})
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if len(report.Groups["api_key"]) != 2 {
		t.Fatalf("api_key groups = %+v, want 2 separate groups", report.Groups["api_key"])
	}
	if report.Groups["api_key"][0].Key != prodID || report.Groups["api_key"][0].Requests != 2 {
		t.Fatalf("top group = %+v, want prodID with 2 requests", report.Groups["api_key"][0])
	}
	if report.Groups["api_key"][1].Key != devID || report.Groups["api_key"][1].Requests != 1 {
		t.Fatalf("second group = %+v, want devID with 1 request", report.Groups["api_key"][1])
	}
	if report.APIKeyLabels[devID] != "••••1234" || report.APIKeyLabels[prodID] != "••••1234" {
		t.Fatalf("APIKeyLabels = %+v", report.APIKeyLabels)
	}

	// 分别筛选 dev-1234 与 prod-1234，确认返回 1 条与 2 条
	for name, tc := range map[string]struct {
		keyID string
		want  int64
	}{
		"dev":  {devID, 1},
		"prod": {prodID, 2},
	} {
		filtered, err := store.Usage(context.Background(), UsageQuery{
			From: from, To: to, Bucket: time.Hour, Location: time.UTC, Stack: "model",
			Filters: UsageFilters{"api_key": {tc.keyID}},
		})
		if err != nil {
			t.Fatalf("Usage(%s): %v", name, err)
		}
		if filtered.Totals.Requests != tc.want {
			t.Fatalf("Usage(%s).Requests = %d, want %d", name, filtered.Totals.Requests, tc.want)
		}
		page, err := store.Records(context.Background(), UsageRecordQuery{
			From: from, To: to, Limit: 50, Filters: UsageFilters{"api_key": {tc.keyID}},
		})
		if err != nil {
			t.Fatalf("Records(%s): %v", name, err)
		}
		if int64(len(page.Items)) != tc.want {
			t.Fatalf("Records(%s) count = %d, want %d", name, len(page.Items), tc.want)
		}
		for _, item := range page.Items {
			if item.APIKey != tc.keyID || item.APIKeyLabel != "••••1234" {
				t.Fatalf("record = %+v", item)
			}
		}
	}

	// CSV 导出只含掩码，不含明文也不含内部哈希
	var csvOut bytes.Buffer
	if err := store.ExportRecords(context.Background(), UsageRecordQuery{From: from, To: to, Limit: 50}, &csvOut); err != nil {
		t.Fatalf("ExportRecords: %v", err)
	}
	csvText := csvOut.String()
	if !strings.Contains(csvText, "••••1234") || strings.Contains(csvText, devKey) || strings.Contains(csvText, prodKey) || strings.Contains(csvText, devID) || strings.Contains(csvText, prodID) {
		t.Fatalf("unexpected CSV content: %s", csvText)
	}

	// 检查数据库所有相关表不含明文 key
	for _, query := range []string{
		`SELECT COUNT(*) FROM requests WHERE api_key IN (?, ?)`,
		`SELECT COUNT(*) FROM hours WHERE api_key IN (?, ?)`,
		`SELECT COUNT(*) FROM days WHERE api_key IN (?, ?)`,
		`SELECT COUNT(*) FROM api_keys WHERE id IN (?, ?) OR mask IN (?, ?)`,
	} {
		var count int
		var err error
		if strings.Contains(query, "OR mask") {
			err = store.reads.QueryRow(query, devKey, prodKey, devKey, prodKey).Scan(&count)
		} else {
			err = store.reads.QueryRow(query, devKey, prodKey).Scan(&count)
		}
		if err != nil || count != 0 {
			t.Fatalf("plaintext check %q: count=%d err=%v", query, count, err)
		}
	}
}

func TestUpgradeLegacyV022SchemaRebuildsRollupsForAPIKey(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", fileURI(dbPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	legacy := `
CREATE TABLE requests (
 id TEXT PRIMARY KEY, time INTEGER NOT NULL, protocol TEXT NOT NULL, path TEXT NOT NULL,
 model TEXT NOT NULL, provider_model TEXT NOT NULL, response_id TEXT NOT NULL, account TEXT NOT NULL,
 status INTEGER NOT NULL, state TEXT NOT NULL, duration_ms INTEGER NOT NULL, first_event_ms INTEGER NOT NULL, queue_ms INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, reply_tokens INTEGER NOT NULL,
 total_tokens INTEGER NOT NULL, tool_calls INTEGER NOT NULL, error TEXT NOT NULL, attempts TEXT NOT NULL,
 thinking TEXT NOT NULL DEFAULT '');
CREATE TABLE hours (
 start INTEGER NOT NULL, model TEXT NOT NULL, account TEXT NOT NULL, protocol TEXT NOT NULL,
 state TEXT NOT NULL, status INTEGER NOT NULL, requests INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, reply_tokens INTEGER NOT NULL, total_tokens INTEGER NOT NULL,
 duration_ms INTEGER NOT NULL, first_event_ms INTEGER NOT NULL, first_events INTEGER NOT NULL, queue_ms INTEGER NOT NULL,
 duration_hist BLOB NOT NULL, first_event_hist BLOB NOT NULL, last_time INTEGER NOT NULL,
 PRIMARY KEY (start, model, account, protocol, state, status)) WITHOUT ROWID;
CREATE TABLE days (
 start INTEGER NOT NULL, model TEXT NOT NULL, account TEXT NOT NULL, protocol TEXT NOT NULL,
 state TEXT NOT NULL, status INTEGER NOT NULL, requests INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, reply_tokens INTEGER NOT NULL, total_tokens INTEGER NOT NULL,
 duration_ms INTEGER NOT NULL, first_event_ms INTEGER NOT NULL, first_events INTEGER NOT NULL, queue_ms INTEGER NOT NULL,
 duration_hist BLOB NOT NULL, first_event_hist BLOB NOT NULL, last_time INTEGER NOT NULL,
 PRIMARY KEY (start, model, account, protocol, state, status)) WITHOUT ROWID;
CREATE TABLE logs (seq INTEGER PRIMARY KEY AUTOINCREMENT, time INTEGER NOT NULL, level TEXT NOT NULL, request_id TEXT NOT NULL, text TEXT NOT NULL, data TEXT NOT NULL);`
	if _, err := raw.Exec(legacy); err != nil {
		t.Fatalf("exec legacy schema: %v", err)
	}
	at := time.Now().UTC().Add(-2 * time.Hour).UnixMilli()
	if _, err := raw.Exec(`INSERT INTO requests VALUES ('old-1',?,'chat','/v1/chat/completions','gemini-4-hydrogen','gemini-4-hydrogen','','acc-1',200,'completed',100,50,0,10,0,20,30,0,'','[]','')`, at); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	_ = raw.Close()

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open upgraded db: %v", err)
	}
	defer store.Close()

	report, err := store.Usage(context.Background(), UsageQuery{
		From: time.Now().UTC().Add(-24 * time.Hour), To: time.Now().UTC().Add(time.Hour),
		Bucket: time.Hour, Location: time.UTC, Stack: "api_key",
	})
	if err != nil {
		t.Fatalf("Usage after upgrade: %v", err)
	}
	if report.Totals.Requests != 1 {
		t.Fatalf("Totals.Requests = %d, want 1", report.Totals.Requests)
	}
}

// TestShortAPIKeysMaskBackHalfWithoutLeakingPlaintext 验证短 API key 只保留后一半（单字符全遮），账本、记录与 CSV 不泄露完整短密钥
func TestShortAPIKeysMaskBackHalfWithoutLeakingPlaintext(t *testing.T) {
	cases := []struct {
		key  string
		want string
	}{
		{"a", "••••"},
		{"ab", "••••b"},
		{"dev", "••••v"},
		{"123", "••••3"},
		{"abcd", "••••cd"},
		{"12345", "••••45"},
		{"123456", "••••456"},
		{"1234567", "••••567"},
		{"dev-1234", "••••1234"},
		{"密钥短", "••••短"},
	}
	for _, tc := range cases {
		if got := logging.MaskAPIKey(tc.key); got != tc.want {
			t.Fatalf("MaskAPIKey(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}

	dbPath := filepath.Join(t.TempDir(), "short.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	base := time.Now().UTC().Add(-time.Minute)
	shortCases := []struct {
		id   string
		key  string
		want string
	}{
		{"req-1", "dev", "••••v"},
		{"req-2", "123", "••••3"},
		{"req-3", "abcd", "••••cd"},
	}
	for i, tc := range shortCases {
		store.Record(logging.RequestInfo{
			ID:         tc.id,
			State:      logging.StateCompleted,
			Protocol:   "chat",
			Method:     "POST",
			Path:       "/v1/chat/completions",
			Model:      "gemini-4-hydrogen",
			Account:    "acc-1",
			APIKey:     logging.APIKeyID(tc.key),
			APIKeyMask: logging.MaskAPIKey(tc.key),
			Status:     200,
			StartedAt:  base.Add(time.Duration(i) * time.Second),
			DurationMS: 50,
		}, nil)
	}
	from, to := base.Add(-time.Hour), base.Add(time.Hour)
	report, err := store.Usage(context.Background(), UsageQuery{From: from, To: to, Bucket: time.Hour, Location: time.UTC, Stack: "api_key"})
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	for _, tc := range shortCases {
		if got := report.APIKeyLabels[logging.APIKeyID(tc.key)]; got != tc.want {
			t.Fatalf("APIKeyLabels[%q] = %q, want %q", tc.key, got, tc.want)
		}
	}
	var csvOut bytes.Buffer
	if err := store.ExportRecords(context.Background(), UsageRecordQuery{From: from, To: to, Limit: 50}, &csvOut); err != nil {
		t.Fatalf("ExportRecords: %v", err)
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(csvOut.String(), "\xef\xbb\xbf"))).ReadAll()
	if err != nil {
		t.Fatalf("csv.ReadAll: %v", err)
	}
	if len(rows) != len(shortCases)+1 {
		t.Fatalf("csv row count = %d, want %d", len(rows), len(shortCases)+1)
	}
	idCol := slices.Index(rows[0], "id")
	keyCol := slices.Index(rows[0], "api_key")
	if idCol < 0 || keyCol < 0 {
		t.Fatalf("csv header missing id or api_key: %v", rows[0])
	}
	gotByID := make(map[string]string, len(shortCases))
	for _, row := range rows[1:] {
		gotByID[row[idCol]] = row[keyCol]
	}
	for _, tc := range shortCases {
		if got, ok := gotByID[tc.id]; !ok || got != tc.want {
			t.Fatalf("csv api_key for %s = (%q, %v), want %q", tc.id, got, ok, tc.want)
		}
	}
}
