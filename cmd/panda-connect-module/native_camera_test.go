package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/cameraapi"
	"github.com/skaronator/panda-connect/internal/bambu"
)

type fakeNativeAccepter struct {
	mu    sync.Mutex
	calls [][]byte
	errs  []error
}

func (f *fakeNativeAccepter) Accept(ctx context.Context, principal, camera string, frame []byte) error {
	if principal != "" || camera != "x1c" || len(frame) == 0 {
		return errors.New("unexpected native camera call")
	}
	f.mu.Lock()
	index := len(f.calls)
	f.calls = append(f.calls, append([]byte(nil), frame...))
	f.mu.Unlock()
	if index < len(f.errs) {
		return f.errs[index]
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

func (f *fakeNativeAccepter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestNativeCameraPublisherStartupRefreshAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		accepter := &fakeNativeAccepter{errs: []error{cameraapi.ErrNoCamera}}
		go runNativeCameraWithTiming(ctx, accepter, bambu.NativeCameraConfig{Name: "x1c", Device: "device"},
			2*time.Second, 4*time.Second, 6*time.Second, time.Second)
		synctest.Wait()
		if accepter.count() != 1 {
			t.Fatalf("startup calls = %d, want 1", accepter.count())
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if accepter.count() != 2 {
			t.Fatalf("retry calls = %d, want 2", accepter.count())
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if accepter.count() != 2 {
			t.Fatalf("publisher retried before refresh: %d", accepter.count())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if accepter.count() != 3 {
			t.Fatalf("refresh calls = %d, want 3", accepter.count())
		}
		cancel()
		synctest.Wait()
		calls := accepter.count()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if accepter.count() != calls {
			t.Fatalf("calls after cancellation = %d, want %d", accepter.count(), calls)
		}
	})
}
