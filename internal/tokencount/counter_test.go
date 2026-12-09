package tokencount

import (
	"slices"
	"strings"
	"testing"
	"time"
)

var referenceCorpus = []string{
	"",
	"Hello, world!",
	"你好，世界！这是一个中文测试句子，包含标点符号、数字 12345 和 English words。",
	"func main() {\n\tfmt.Println(\"hello \\n world\")\n}\n",
	"🚀✨🔥 Emoji byte fallback test: 👨‍👩‍👧‍👦 café naïve résumé",
	"<start_of_turn>user\nExplain BPE tokenization in 3 bullets.<end_of_turn>\n<start_of_turn>model\n",
	"  leading   multiple   spaces   and\ttabs\r\nlines  ",
	strings.Repeat("The quick brown fox jumps over the lazy dog. 你好世界 2026!\n", 80),
}

// referenceCounts 与 referenceDecode 取自基线 go-sentencepiece v0.7.1 对同一内嵌词表的输出
var referenceCounts = []int{0, 4, 25, 18, 19, 18, 14, 1600}

const referenceDecode = " reintroducedalarına tẩy<unused94><unused95></html><h6>                        "

func TestCompactBPEEquivalenceAndEviction(t *testing.T) {
	// 清空词表与缓存状态，验证首次加载、编码还原与空闲回收
	tokenizerState.mu.Lock()
	tokenizerState.bpe = nil
	if tokenizerState.timer != nil {
		tokenizerState.timer.Stop()
		tokenizerState.timer = nil
	}
	tokenizerState.mu.Unlock()
	chunks.Lock()
	clear(chunks.tokens)
	chunks.Unlock()

	counts := make([]int, len(referenceCorpus))
	for i, s := range referenceCorpus {
		counts[i] = Text(s)
	}
	if !slices.Equal(counts, referenceCounts) {
		t.Fatalf("counts mismatch: got %v, want %v", counts, referenceCounts)
	}

	decSample, err := Decode([]int{2, 235248, 235274, 235284, 100, 101, 228, 189, 160, 0, 1})
	if err != nil {
		t.Fatalf("Decode sample: %v", err)
	}
	if decSample != referenceDecode {
		t.Fatalf("Decode mismatch:\n got=%q\nwant=%q", decSample, referenceDecode)
	}
	// 验证字节回退 UTF-8 还原（"你" = 0xE4 0xBD 0xA0）与 <unk>
	bpe := tokenizer()
	byteIDs := make([]int, 0, 3)
	for _, b := range []byte("你") {
		found := -1
		for id, v := range bpe.idToByte {
			if v == b {
				found = id
				break
			}
		}
		if found < 0 {
			t.Fatalf("missing byte token 0x%02x", b)
		}
		byteIDs = append(byteIDs, found)
	}
	if got, err := Decode(byteIDs); err != nil || got != "你" {
		t.Fatalf("byte fallback decode got %q err=%v, want \"你\"", got, err)
	}
	if got, err := Decode([]int{bpe.unknownID}); err != nil || got != bpe.unkSurface {
		t.Fatalf("unk decode got %q err=%v, want %q", got, err, bpe.unkSurface)
	}
	if _, err := Decode([]int{-1}); err == nil {
		t.Fatal("expected error for negative token id")
	}
	if _, err := Decode([]int{999999}); err == nil {
		t.Fatal("expected error for out-of-range token id")
	}

	// 验证空闲回收后释放词表引用，且下一次计数可透明重载并得到相同结果
	t.Cleanup(func() {
		tokenizerState.mu.Lock()
		if tokenizerState.timer != nil {
			tokenizerState.timer.Stop()
			tokenizerState.timer = nil
		}
		tokenizerState.bpe = nil
		tokenizerState.mu.Unlock()
	})
	tokenizerState.mu.Lock()
	if tokenizerState.timer != nil {
		tokenizerState.timer.Stop()
	}
	tokenizerState.lastUsed = time.Now().Add(-idleTimeout - time.Second)
	tokenizerState.mu.Unlock()
	evictTokenizer()

	tokenizerState.mu.Lock()
	evictedBPE, evictedTimer := tokenizerState.bpe, tokenizerState.timer
	tokenizerState.mu.Unlock()
	if evictedBPE != nil || evictedTimer != nil {
		t.Fatalf("空闲超过阈值后未释放词表引用: bpe=%v timer=%v", evictedBPE != nil, evictedTimer != nil)
	}

	chunks.Lock()
	clear(chunks.tokens)
	chunks.Unlock()
	if got := Text(referenceCorpus[2]); got != referenceCounts[2] {
		t.Fatalf("淘汰后重载计数 = %d, want %d", got, referenceCounts[2])
	}
	tokenizerState.mu.Lock()
	reloaded := tokenizerState.bpe != nil
	tokenizerState.mu.Unlock()
	if !reloaded {
		t.Fatal("淘汰后再次调用未重新加载词表")
	}
}

func BenchmarkTextUncached(b *testing.B) {
	sample := strings.Repeat("The quick brown fox jumps over the lazy dog. 你好世界 2026!\n", 40)
	_ = Text("warmup")
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		chunks.Lock()
		clear(chunks.tokens)
		chunks.Unlock()
		_ = Text(sample)
	}
}
