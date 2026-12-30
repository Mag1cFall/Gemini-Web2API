package gemini

import (
	"strings"
	"testing"
)

func TestDedupeThoughtSnapshotTaskRepeats(t *testing.T) {
	paragraphs := []string{
		"Reviewing project configuration files for conflicting options",
		"Checking error handling paths around resource cleanup",
		"Tracing reconnect logic for stale session references",
		"检查状态恢复流程中的边界条件",
	}
	summary := strings.Join(paragraphs, "\n\n")
	frame1 := strings.Join(paragraphs, "\n\n\n\n") + "\n\n\n\n" + summary + "\n\n"

	got1 := dedupeThoughtSnapshot(frame1)
	if got1 != summary {
		t.Fatalf("frame1 dedupe mismatch:\ngot:  %q\nwant: %q", got1, summary)
	}

	frame2 := frame1 + "\n\n" + summary + "\n\n"
	got2 := dedupeThoughtSnapshot(frame2)
	if _, changed := diffSnapshot(EventThought, 0, got1, got2); changed {
		t.Fatalf("expected no thought diff on repeated summary, got %q", got2)
	}

	frame3 := frame2 + "\n\nVerifying final recovery behavior\n\n"
	got3 := dedupeThoughtSnapshot(frame3)
	event, changed := diffSnapshot(EventThought, 0, got2, got3)
	if !changed || event.Operation != SnapshotAppend || event.Delta != "\n\nVerifying final recovery behavior" {
		t.Fatalf("unexpected new thought event: changed=%v op=%v delta=%q", changed, event.Operation, event.Delta)
	}
}

func TestDedupeThoughtSnapshotIncrementalPrefix(t *testing.T) {
	p1 := "Checking service health status"
	p2 := "Inspecting state restore logic"

	s1 := dedupeThoughtSnapshot(p1 + "\n\n" + p2 + "\n\n")
	s2 := dedupeThoughtSnapshot(p1 + "\n\n" + p2 + "\n\nChecking service")
	if s2 != s1 {
		t.Fatalf("expected incomplete duplicate prefix to be held, got %q", s2)
	}

	s3 := dedupeThoughtSnapshot(p1 + "\n\n" + p2 + "\n\nChecking service timeout limits")
	event, changed := diffSnapshot(EventThought, 0, s2, s3)
	if !changed || event.Operation != SnapshotAppend || event.Delta != "\n\nChecking service timeout limits" {
		t.Fatalf("unexpected diverged paragraph event: changed=%v op=%v delta=%q", changed, event.Operation, event.Delta)
	}
}
