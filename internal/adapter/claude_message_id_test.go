package adapter

import (
	"strings"
	"testing"
)

func TestConcurrentClaudeMessageIDs(t *testing.T) {
	const workers, perWorker = 32, 128
	start := make(chan struct{})
	ids := make(chan string, workers*perWorker)
	for range workers {
		go func() {
			<-start
			for range perWorker {
				ids <- newClaudeMessageID()
			}
		}()
	}
	close(start)
	seen := make(map[string]struct{}, workers*perWorker)
	for range workers * perWorker {
		id := <-ids
		if len(id) <= len("msg_") || !strings.HasPrefix(id, "msg_") {
			t.Fatalf("invalid Claude message id: %q", id)
		}
		if _, duplicate := seen[id]; duplicate {
			t.Fatalf("two concurrent messages received the same id: %s", id)
		}
		seen[id] = struct{}{}
	}
	// Pre-upgrade numeric IDs and new opaque IDs remain unchanged on lookup.
	oldContinuation := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(oldContinuation) })
	for _, id := range []string{"msg_1796830510974035600", newClaudeMessageID()} {
		if got := conversationKey(id, "", ""); got != id {
			t.Fatalf("previous_response_id %q resolved to %q", id, got)
		}
	}
}
