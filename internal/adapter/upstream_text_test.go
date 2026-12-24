package adapter

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/tokencount"
)

func TestUpstreamTextSample(t *testing.T) {
	req, _ := logging.NewRequest(context.Background(), "POST", "/test", "")
	start := req.Snapshot().StartedAt
	acc := NewEventAccumulator()
	var sample upstreamTextSample
	receive := func(offset time.Duration, event gemini.Event) {
		t.Helper()
		if err := acc.Apply(event); err != nil {
			t.Fatal(err)
		}
		sample.observe(event, acc, start.Add(offset))
	}

	first := strings.Repeat("首段正文。", 200)
	extra := "增加的文本。🚀\n"
	receive(time.Second, gemini.Event{Kind: gemini.EventThought, Snapshot: "思考"})
	receive(2*time.Second, gemini.Event{Kind: gemini.EventText, Candidate: 1, Snapshot: "旁支"})
	receive(3*time.Second, gemini.Event{Kind: gemini.EventText, Snapshot: " "})
	receive(4*time.Second, gemini.Event{Kind: gemini.EventText, Snapshot: first})
	receive(5*time.Second+125*time.Microsecond, gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: extra})
	receive(8*time.Second, gemini.Event{Kind: gemini.EventText, Snapshot: first + extra})
	receive(9*time.Second, gemini.Event{Kind: gemini.EventDone, FinishReason: gemini.FinishStop, Usage: &gemini.Usage{CompletionTokens: 999999}})
	req.SetResult("model", "", "stop")
	req.SetUsage(10, 42, acc.Usage.CompletionTokens)
	sample.record(req)
	info := req.Finish(200, false)
	got := info.UpstreamText
	want := tokencount.Text(first+extra) - tokencount.Text(first)
	if got == nil || got.FirstMS != 4000 || got.LastMS != 5000 || got.SpanUS != 1_000_125 ||
		got.AfterFirstBytes != len(extra) || got.AfterFirstEstimatedTokens != want || want <= 0 {
		t.Fatalf("上游正文观测值 = %+v，期望增量 %d tokens、%d bytes", got, want, len(extra))
	}
	if info.Usage.ReplyTokens != 999999 || info.Usage.ReasoningTokens != 42 {
		t.Fatalf("观测不应改变用量: %+v", info.Usage)
	}
	receive(10*time.Second, gemini.Event{Kind: gemini.EventText, Snapshot: "改写正文"})
	if !sample.rewritten {
		t.Fatal("改写后的快照不应推算增量速度")
	}
}
