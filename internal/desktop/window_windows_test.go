//go:build desktop && windows

package desktop

import (
	"errors"
	"runtime"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRunWindowUIThreadPropagatesErrorAndWaitsForExit(t *testing.T) {
	wantErr := errors.New("boom")
	var tid atomic.Uint32
	gotErr := runWindowUIThread(func() error {
		tid.Store(windows.GetCurrentThreadId())
		if tid.Load() == windows.GetCurrentThreadId() {
			return wantErr
		}
		return nil
	})
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("got err %v, want %v", gotErr, wantErr)
	}
	if tid.Load() == 0 || tid.Load() == windows.GetCurrentThreadId() {
		t.Fatalf("expected fn to run on dedicated OS thread, got tid=%d caller=%d", tid.Load(), windows.GetCurrentThreadId())
	}
	// 确认 runWindowUIThread 返回时对应线程已经退出
	h, err := windows.OpenThread(windows.SYNCHRONIZE, false, tid.Load())
	if err == nil {
		wait, waitErr := windows.WaitForSingleObject(h, 100)
		_ = windows.CloseHandle(h)
		if waitErr != nil || wait != windows.WAIT_OBJECT_0 {
			t.Fatalf("expected UI thread %d to have exited before return, wait=%d err=%v", tid.Load(), wait, waitErr)
		}
	}
	_ = runtime.GOMAXPROCS(0)
}
