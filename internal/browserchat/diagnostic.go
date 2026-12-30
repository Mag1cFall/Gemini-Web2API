package browserchat

import (
	"context"
	"errors"
	"fmt"
)

// Never return raw CDP exceptions, page text, user data or URLs via the worker.
// The action is selected by this package; page-reported causes are allowlisted.
type pageWaitError struct{ reason string }

func (e *pageWaitError) Error() string { return e.reason }
func (e *pageWaitError) Unwrap() error { return context.DeadlineExceeded }

// ErrComposerFill identifies resource and editing failures before submission.
// A different account would render the same prompt in the same worker.
var ErrComposerFill = errors.New("Gemini composer fill failed")

type actionFailure struct {
	op  string
	err error
}

func (e *actionFailure) Error() string { return fmt.Sprintf("Gemini %s: %s", e.op, e.err) }
func (e *actionFailure) Unwrap() error { return e.err }
func (e *actionFailure) Is(target error) bool {
	if target != ErrComposerFill || e.op != "fill" {
		return false
	}
	_, cause := actionDiagnostic(e)
	switch cause {
	case "timeout", "Chromium connection closed", "Chromium connection interrupted", "cannot fill Gemini composer", "Gemini page script error":
		return true
	}
	return false
}

func actionDiagnostic(err error) (string, string) {
	var action *actionFailure
	op := "navigation"
	if errors.As(err, &action) {
		switch action.op {
		case "open", "list", "choose", "fill", "send", "answer":
			op = action.op
		}
		err = action.err
	}
	cause := "operation failed"
	var wait *pageWaitError
	if errors.Is(err, context.DeadlineExceeded) && !errors.As(err, &wait) {
		cause = "timeout"
	} else if errors.Is(err, context.Canceled) {
		cause = "cancelled"
	} else {
		switch err.Error() {
		case "Gemini account mismatch", "ambiguous Gemini account", "interactive verification required", "requested Gemini model unavailable", "Gemini prepared page is not empty", "Gemini answer stream interrupted", "Gemini composer already contains a draft", "cannot fill Gemini composer", "Gemini composer text mismatch", "unexpected origin", "unexpected Gemini navigation", "unexpected Gemini workspace", "unverified Gemini workspace", "Gemini navigation failed", "Chromium connection interrupted", "Chromium connection closed", "Chromium Runtime.evaluate failed", "Chromium Target.attachToTarget failed", "Chromium Page.getFrameTree failed", "Chromium Page.navigate failed", "Chromium Runtime.enable failed", "Chromium Runtime.disable failed", "Gemini page script error", "Gemini model selection not confirmed", "Gemini model menu not ready", "Gemini composer not ready", "Gemini send button not ready", "Gemini answer not ready", "Gemini model picker not ready", "Gemini account not visible", "Gemini page busy":
			cause = err.Error()
		}
	}
	return op, cause
}
