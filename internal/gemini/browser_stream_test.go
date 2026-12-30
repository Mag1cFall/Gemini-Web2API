package gemini

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
)

func TestBrowserToolSnapshot(t *testing.T) {
	const header = "纯文本\nnotes\ncontent_copy\n"
	const start = "[Call:lookup]\n[Arg:name]\n"
	const end = "\n[/Arg]\n[/Call]"
	const pair = start + header + "sample\n[/Arg]\n[Arg:region]\n\nPlain text\nnotes\ncontent_copy\nnorth" + end
	want := start + "sample\n[/Arg]\n[Arg:region]\n\nnorth" + end
	if got := browserToolSnapshot(pair); got != want {
		t.Fatalf("two arguments: %q", got)
	}
	for _, text := range []string{
		header + "正文", "[Arg:name]\n" + header + "sample", start + "sample" + end,
		start + "```\n" + header + "sample\n```" + end, "```text\n" + pair + "\n```",
		start + "sample\n" + header + "literal" + end, start + "纯文本\nnotes\ncontent_", start + "纯文本\nnotes\ncopy\nvalue" + end,
		start + "ok" + end + "\n[Arg:name]\n" + header + "sample",
	} {
		if got := browserToolSnapshot(text); got != text {
			t.Fatalf("altered literal %q", text)
		}
	}
}

func TestBrowserStability(t *testing.T) {
	for _, x := range []struct {
		value string
		want  time.Duration
	}{{"", 200 * time.Millisecond}, {"invalid", 200 * time.Millisecond}, {"-1s", 200 * time.Millisecond}, {"5m", 200 * time.Millisecond}, {" 1500ms ", 1500 * time.Millisecond}, {"100ms", 100 * time.Millisecond}} {
		t.Setenv("GEMINI_ENTERPRISE_STREAM_STABILITY", x.value)
		if got := browserStability(); got != x.want {
			t.Fatalf("%q: %v", x.value, got)
		}
	}
	for n, want := range map[int]int{0: 0, 31: 0, 32: 0, 33: 1, 400: 350, 2048: 1920} {
		text := strings.Repeat("🦊", n)
		if got := browserPrefix(text); got != 4*want {
			t.Fatalf("prefix length for %d runes = %d", n, got)
		}
	}
}

func TestEnterpriseBrowserStablePrefix(t *testing.T) {
	t.Setenv("GEMINI_ENTERPRISE_STREAM_STABILITY", "800ms")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var times []time.Duration
		var out []string
		base := strings.Repeat("中文🦊", 30)
		final := base + "正确的尾部" + strings.Repeat("\n    return value", 9)
		err := stableBrowserChat(t.Context(), func(ctx context.Context, push func(string) error) error {
			steps := []struct {
				snapshot string
				hold     time.Duration
			}{
				{"Translating and explaining that phrase...", 17 * time.Second},
				{"正在分析问题并整理回答……", 3 * time.Second},
				{base + "草稿A", 500 * time.Millisecond},
				{base + "正确的尾部", 500 * time.Millisecond},
				{final, 2 * time.Second},
			}
			for _, step := range steps {
				if err := push(step.snapshot); err != nil {
					return err
				}
				time.Sleep(step.hold)
			}
			return nil
		}, func(s string) error { out = append(out, s); times = append(times, time.Since(start)); return nil })
		if err != nil || len(out) < 3 || out[len(out)-1] != final || times[0] != 20800*time.Millisecond || times[1] >= 23*time.Second {
			t.Fatalf("err=%v emitted at %v", err, times)
		}
		prev := ""
		for _, v := range out {
			if !utf8.ValidString(v) || !strings.HasPrefix(final, v) || !strings.HasPrefix(v, prev) || prev == v {
				t.Fatalf("bad prefix %q", v)
			}
			prev = v
		}
	})
}

func TestEnterpriseBrowserFinalSnapshot(t *testing.T) {
	t.Setenv("GEMINI_ENTERPRISE_STREAM_STABILITY", "500ms")
	for _, test := range []struct {
		name    string
		changes []string
	}{
		{"major rewrite", []string{strings.Repeat("old ", 32), strings.Repeat("新", 130), strings.Repeat("答案", 110)}},
		{"real ellipsis", []string{"The requested literal line is deliberately long..."}},
		{"short draft", []string{"T", "Translating", "Translating"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out []string
				start := time.Now()
				err := stableBrowserChat(t.Context(), func(ctx context.Context, push func(string) error) error {
					for _, text := range test.changes {
						if err := push(text); err != nil {
							return err
						}
						time.Sleep(150 * time.Millisecond)
					}
					time.Sleep(9 * time.Second)
					return nil
				}, func(v string) error {
					if time.Since(start) < 9*time.Second {
						t.Error("unstable output escaped")
					}
					out = append(out, v)
					return nil
				})
				if err != nil || len(out) != 1 || out[0] != test.changes[len(test.changes)-1] {
					t.Fatalf("%v got %q", err, out)
				}
			})
		})
	}
}

func TestEnterpriseBrowserFirstText(t *testing.T) {
	t.Setenv("GEMINI_ENTERPRISE_STREAM_STABILITY", "")
	for _, tc := range []struct {
		name, answer string
		after        time.Duration
	}{
		{"short integer", "42", 6881 * time.Millisecond},
		{"atomic", "OK", 3 * time.Second},
		{"long after status", strings.Repeat("这句话的意思是节点并非异常 IP 的候选。", 32), 27756 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var times []time.Duration
				var last string
				err := stableBrowserChat(t.Context(), func(ctx context.Context, push func(string) error) error {
					if tc.after > 7*time.Second {
						time.Sleep(7074 * time.Millisecond)
						if err := push("Translating and explaining that phrase..."); err != nil {
							return err
						}
					}
					time.Sleep(tc.after - time.Since(start))
					if err := push(tc.answer); err != nil {
						return err
					}
					time.Sleep(2570 * time.Millisecond)
					return nil
				}, func(text string) error {
					if text == "" || !strings.HasPrefix(tc.answer, text) || !strings.HasPrefix(text, last) {
						t.Fatalf("bad prefix %q", text)
					}
					times = append(times, time.Since(start))
					last = text
					return nil
				})
				if err != nil || len(times) == 0 || times[0] != tc.after+200*time.Millisecond || last != tc.answer {
					t.Fatalf("release=%v result=%q err=%v", times, last, err)
				}
			})
		})
	}
	for _, s := range []string{"-", "1.", "O", "正在分析…", "Thinking...", "Step 1", "-2+", "123456789012345678901"} {
		if browserAtomicAnswer(s) {
			t.Errorf("released draft %q", s)
		}
	}
}

func TestEnterpriseBrowserShortGrowth(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"First", " part", true}, {"Translating", " and explaining", false}, {"Thinking", "...", false}, {"正在查找", " 方案", false}, {"请稍候", "…", false}, {"O", "K", false}, {"短句子", "，后面还有", true},
	} {
		if got := shortBrowserPrefix(tc.a, tc.b); got != tc.want {
			t.Errorf("%q + %q: %t", tc.a, tc.b, got)
		}
	}
}

func TestEnterpriseBrowserLateRewrite(t *testing.T) {
	t.Setenv("GEMINI_ENTERPRISE_STREAM_STABILITY", "500ms")
	synctest.Test(t, func(t *testing.T) {
		first := strings.Repeat("a", 100)
		replacement := strings.Repeat("b", 145)
		var emitted []string
		err := stableBrowserChat(t.Context(), func(ctx context.Context, push func(string) error) error {
			for _, s := range []string{first, "short conflicting draft", replacement} {
				if err := push(s); err != nil {
					return err
				}
				time.Sleep(time.Second)
			}
			return nil
		}, func(s string) error { emitted = append(emitted, s); return nil })
		if err != nil || len(emitted) != 2 || emitted[0] != first[:68] || emitted[1] != replacement {
			t.Fatalf("unexpected rewrite: %v %q", err, emitted)
		}
		if e, _ := diffSnapshot(EventText, 0, emitted[0], emitted[1]); e.Operation != SnapshotReplace {
			t.Fatal("a committed conflict must not be silently appended")
		}
	})
}

func TestEnterpriseBrowserAbort(t *testing.T) {
	t.Setenv("GEMINI_ENTERPRISE_STREAM_STABILITY", "500ms")
	synctest.Test(t, func(t *testing.T) {
		sentinel := errors.New("writer closed")
		stopped := make(chan struct{})
		err := stableBrowserChat(t.Context(), func(ctx context.Context, push func(string) error) error {
			defer close(stopped)
			if err := push(strings.Repeat("data", 40)); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}, func(string) error { return sentinel })
		if !errors.Is(err, sentinel) {
			t.Fatal(err)
		}
		select {
		case <-stopped:
		default:
			t.Fatal("browser left active")
		}
	})
	for _, cause := range []error{browserchat.ErrLoginRequired, context.Canceled} {
		err := stableBrowserChat(t.Context(), func(ctx context.Context, push func(string) error) error {
			if err := push("pending"); err != nil {
				return err
			}
			return cause
		}, func(string) error { t.Fatal("flushed failed answer"); return nil })
		if !errors.Is(err, cause) {
			t.Fatal(err)
		}
	}
}
