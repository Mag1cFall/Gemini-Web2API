package gemini

import "testing"

func TestUnwrapSearchLinks(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "relative file path with line anchor",
			in:   "见 [README.md:35](https://www.google.com/search?q=tools/remote-control/README.md%23L35) 和 [docs/images/](https://www.google.com/search?q=tools/remote-control/docs/images/)",
			want: "见 [README.md:35](tools/remote-control/README.md#L35) 和 [docs/images/](tools/remote-control/docs/images/)",
		},
		{
			name: "label with spaces",
			in:   "参考 [Android 指南](https://www.google.com/search?q=docs/guides/android.md)",
			want: "参考 [Android 指南](docs/guides/android.md)",
		},
		{
			name: "external url wrapped in google search",
			in:   "视频：[BV1HTCQzrEXN](https://www.google.com/search?q=https://www.bilibili.com/video/BV1HTCQzrEXN)",
			want: "视频：[BV1HTCQzrEXN](https://www.bilibili.com/video/BV1HTCQzrEXN)",
		},
		{
			name: "bare filename",
			in:   "修改 [README.md](https://www.google.com/search?q=README.md) 即可",
			want: "修改 [README.md](README.md) 即可",
		},
		{
			name: "preserve real multi-word google search",
			in:   "搜索 [Golang 正则](https://www.google.com/search?q=golang+regexp)",
			want: "搜索 [Golang 正则](https://www.google.com/search?q=golang+regexp)",
		},
		{
			name: "preserve single word google search",
			in:   "搜索 [Rust](https://www.google.com/search?q=Rust)",
			want: "搜索 [Rust](https://www.google.com/search?q=Rust)",
		},
		{
			name: "preserve multi-param google search",
			in:   "搜索 [结果](https://www.google.com/search?q=README.md&hl=en)",
			want: "搜索 [结果](https://www.google.com/search?q=README.md&hl=en)",
		},
		{
			name: "preserve fenced code block",
			in:   "```md\n[README.md](https://www.google.com/search?q=tools/remote-control/README.md)\n```",
			want: "```md\n[README.md](https://www.google.com/search?q=tools/remote-control/README.md)\n```",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := unwrapSearchLinks(tc.in); got != tc.want {
				t.Fatalf("unwrapSearchLinks(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestUnwrapSearchLinksWithAutolinkAndStreamingHoldback(t *testing.T) {
	// Autolink wrapped in Google Search should restore all the way back to bare URL.
	raw := "地址：[https://example.com/a](https://www.google.com/search?q=https://example.com/a)"
	if got := restoreAutolinks(unwrapSearchLinks(raw)); got != "地址：https://example.com/a" {
		t.Fatalf("got %q", got)
	}

	// Streaming holdback when label contains spaces and Google search wrapper is incomplete.
	partial := "参考 [Android 指南](https://www.google.com/search?q=docs/guides/an"
	cut := pendingTailStart(partial)
	if got := partial[:cut]; got != "参考 [Android 指南" {
		t.Fatalf("partial holdback got %q, want %q", got, "参考 [Android 指南")
	}

	// Partial prefix of wrapper itself.
	partialPrefix := "参考 [Android 指南](https://www.goo"
	cut = pendingTailStart(partialPrefix)
	if got := partialPrefix[:cut]; got != "参考 [Android 指南" {
		t.Fatalf("prefix holdback got %q, want %q", got, "参考 [Android 指南")
	}

	// Normal non-google link should not be held back after diverging.
	normalPartial := "参考 [Android 指南](https://github.com/foo"
	if cut := pendingTailStart(normalPartial); cut != len(normalPartial) {
		t.Fatalf("unexpected holdback at %d for %q", cut, normalPartial)
	}
}
