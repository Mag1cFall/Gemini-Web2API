package logging

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUpstreamTextSampleVisibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  string
		multi  bool
		span   time.Duration
		show   bool
		tokens int
	}{
		{"首块到齐", StateCompleted, false, 0, true, 0},
		{"不足一毫秒", StateCompleted, false, 900 * time.Microsecond, true, 0},
		{"正常完成", StateCompleted, false, time.Second, true, 5},
		{"多次生成", StateCompleted, true, time.Second, false, 0},
		{"中断", StateCancelled, false, time.Second, false, 0},
		{"失败", StateFailed, false, time.Second, false, 0},
		{"调用工具", StateToolCalls, false, time.Second, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(0, 0)
			req := &Request{started: start, info: RequestInfo{State: tc.state}}
			req.SetResult("model", "", "stop")
			first := start.Add(500*time.Millisecond + 500*time.Microsecond)
			req.SetUpstreamText(first, first.Add(tc.span), 5, 12)
			if tc.multi {
				req.SetResult("model", "", "length")
			}
			got := req.snapshotLocked(start.Add(10 * time.Second)).UpstreamText
			if (got != nil) != tc.show || got != nil && got.AfterFirstEstimatedTokens != tc.tokens {
				t.Fatalf("正文时间或估算值不符合预期: %+v", got)
			}
		})
	}
}

func TestFinishMessageUsesUpstreamTextWindow(t *testing.T) {
	cases := []struct {
		name  string
		info  RequestInfo
		want  string
		exist bool
	}{
		{
			name: "思考与收尾不计入正文速度",
			info: RequestInfo{
				State:        StateCompleted,
				Status:       200,
				Model:        "gemini-4-hydrogen",
				FirstEventMS: 500,
				DurationMS:   12500,
				UpstreamText: &UpstreamText{FirstMS: 1500, LastMS: 2500, SpanUS: 1_000_000, AfterFirstEstimatedTokens: 99, AfterFirstBytes: 300},
				Usage:        &Usage{InputTokens: 10, ReplyTokens: 100, OutputTokens: 100, AfterFirstTokens: 11, TotalTokens: 110},
			},
			want:  "99.0 tokens/s",
			exist: true,
		},
		{
			name: "首块带99个token其余1个历时1秒",
			info: RequestInfo{
				State:        StateCompleted,
				Status:       200,
				Model:        "gemini-4-hydrogen",
				FirstEventMS: 500,
				DurationMS:   1500,
				UpstreamText: &UpstreamText{FirstMS: 500, LastMS: 1500, SpanUS: 1_000_000, AfterFirstEstimatedTokens: 1, AfterFirstBytes: 3},
				Usage:        &Usage{InputTokens: 10, ReplyTokens: 100, OutputTokens: 100, AfterFirstTokens: 99, TotalTokens: 110},
			},
			want:  "1.0 tokens/s",
			exist: true,
		},
		{
			name: "整段输出在首块到齐时不显示速度",
			info: RequestInfo{
				State:        StateCompleted,
				Status:       200,
				Model:        "gemini-4-hydrogen",
				FirstEventMS: 500,
				DurationMS:   501,
				UpstreamText: &UpstreamText{FirstMS: 500, LastMS: 500},
				Usage:        &Usage{InputTokens: 10, ReplyTokens: 100, OutputTokens: 100, AfterFirstTokens: 99, TotalTokens: 110},
			},
			exist: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, fields := finishMessage(tc.info, "")
			hasSpeed := slices.ContainsFunc(fields, func(f Field) bool {
				return f.Value == tc.want
			})
			anySpeed := slices.ContainsFunc(fields, func(f Field) bool {
				return len(f.Value) > 8 && f.Value[len(f.Value)-8:] == "tokens/s"
			})
			if tc.exist && !hasSpeed {
				t.Fatalf("期望包含速度 %q，实际字段: %+v", tc.want, fields)
			}
			if !tc.exist && anySpeed {
				t.Fatalf("期望不输出速度，实际字段: %+v", fields)
			}
		})
	}
}

// TestRetryAverageSpeedUsesWinningAttemptFirstEvent 验证重试后日志平均速度按成功尝试自己的首事件计时，同时保留请求级首事件延迟
func TestRetryAverageSpeedUsesWinningAttemptFirstEvent(t *testing.T) {
	_, events, cancel := Subscribe(0)
	defer cancel()

	req, _ := NewRequest(context.Background(), "POST", "/v1/chat/completions", "127.0.0.1")
	req.Begin("chat", "gemini-4-hydrogen", false, 1, 0)
	req.AccountReady("acc-1", "gemini-4-hydrogen")

	// 第一次尝试在第 10 秒收到思考后失败
	req.mu.Lock()
	req.started = time.Now().Add(-10 * time.Second)
	req.mu.Unlock()
	req.UpstreamEvent("thought")
	req.AttemptFailed("acc-1", 502, errors.New("upstream error"))
	req.RetryLastAttempt()

	// 第二次尝试在第 18 秒收到首事件，第 19 秒结束并输出 100 个首块后 token
	req.AccountReady("acc-2", "gemini-4-hydrogen")
	req.mu.Lock()
	req.started = time.Now().Add(-18 * time.Second)
	req.mu.Unlock()
	req.UpstreamEvent("text")

	req.mu.Lock()
	req.started = time.Now().Add(-19 * time.Second)
	req.mu.Unlock()
	req.SetUsage(10, 0, 100)
	req.SetAfterFirstTokens(42)
	req.SetUpstreamText(req.started.Add(18*time.Second), req.started.Add(19*time.Second), 100, 300)
	info := req.Finish(200, false)

	if info.FirstEventMS < 9500 || info.FirstEventMS > 10500 {
		t.Fatalf("请求级首事件时间 FirstEventMS = %d ms，应保留约 10000 ms", info.FirstEventMS)
	}

	var finished *Event
	timeout := time.After(time.Second)
	for finished == nil {
		select {
		case ev := <-events:
			if ev.Event == EventRequestFinished && ev.Request != nil && ev.Request.ID == info.ID {
				copyEv := ev
				finished = &copyEv
			}
		case <-timeout:
			t.Fatal("未收到请求完成日志事件")
		}
	}

	var speedField string
	for _, f := range finished.Fields {
		if strings.HasSuffix(f.Value, " tokens/s") {
			speedField = f.Value
			break
		}
	}
	if speedField == "" {
		t.Fatalf("完成日志缺少输出速度字段: %+v", finished.Fields)
	}
	speed, err := strconv.ParseFloat(strings.TrimSuffix(speedField, " tokens/s"), 64)
	if err != nil {
		t.Fatalf("解析速度 %q 失败: %v", speedField, err)
	}
	if speed < 90 || speed > 110 {
		t.Fatalf("重试成功后的平均速度 = %.1f tokens/s（字段 %q），应按成功尝试首事件计时约 100.0 tokens/s", speed, speedField)
	}
}
