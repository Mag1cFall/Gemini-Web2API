package browserchat

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBrowserNavigationWait(t *testing.T) {
	p := &runtimePage{origin: "https://enterprise.gemini.google.com"}
	for _, raw := range []string{"https://accounts.google.com/", "chrome://newtab/", "https://enterprise.gemini.google.com.example.com/", "https://user@enterprise.gemini.google.com/"} {
		if err := p.validateURL(raw); err == nil || !isOpeningTransition(err) {
			t.Fatalf("untrusted URL allowed: %s", raw)
		}
	}
	if isOpeningTransition(errors.New("account mismatch")) {
		t.Fatal("unexpected transition")
	}
}
func TestBrowserActionDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		err        error
		op, reason string
	}{
		{&actionFailure{"choose", errors.New("requested Gemini model unavailable")}, "choose", "requested Gemini model unavailable"},
		{&actionFailure{"fill", errors.New("sensitive page text")}, "fill", "operation failed"},
		{&actionFailure{"sensitive", context.DeadlineExceeded}, "navigation", "timeout"},
		{&actionFailure{"fill", &pageWaitError{reason: "Gemini model selection not confirmed"}}, "fill", "Gemini model selection not confirmed"},
	} {
		op, cause := actionDiagnostic(tc.err)
		if op != tc.op || cause != tc.reason || strings.Contains(cause, "sensitive") {
			t.Fatal(op, cause)
		}
	}
}
