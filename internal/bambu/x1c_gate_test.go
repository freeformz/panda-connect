package bambu

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func gateMedia(presentUntil time.Time) *x1cMedia {
	m := &x1cMedia{removed: make(chan struct{})}
	m.observeReport([]byte(`{"print":{"sdcard":true}}`), true, presentUntil, []byte(`"IDLE"`))
	return m
}

func gateStorage(m *x1cMedia) *x1cStorage {
	s := newX1CStorage(nil, "/", nil)
	s.media, s.uploadOptIn = m, true
	return s
}

func TestX1CMediaUploadGateStalePositiveRefreshAndOmitted(t *testing.T) {
	m := gateMedia(time.Now().Add(-time.Second))
	s := gateStorage(m)
	var refreshes atomic.Int32
	s.refreshUpload = func(context.Context) error {
		refreshes.Add(1)
		m.observeReport([]byte(`{"print":{"sdcard":true}}`), true, time.Now().Add(time.Minute), []byte(`"IDLE"`))
		return nil
	}
	m.observeReport([]byte(`{"print":{"msg":1}}`), false, time.Now().Add(time.Minute), []byte(`"IDLE"`))
	if !s.uploadRefreshNeeded() {
		t.Fatal("omitted delta renewed stale positive")
	}
	if err := s.refreshUploadIfNeeded(t.Context()); err != nil {
		t.Fatal(err)
	}
	if refreshes.Load() != 1 || !s.uploadReady() {
		t.Fatalf("refreshes=%d ready=%t", refreshes.Load(), s.uploadReady())
	}
	if err := s.refreshUploadIfNeeded(t.Context()); err != nil {
		t.Fatal(err)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refresh was not rate limited: %d", refreshes.Load())
	}
	m.observeReport([]byte(`{"print":{"sdcard":false}}`), false, time.Now().Add(time.Minute), []byte(`"IDLE"`))
	if s.uploadRefreshNeeded() {
		t.Fatal("negative media requested a positive refresh")
	}
	m.observeReport([]byte(`{"print":{"msg":1}}`), true, time.Now().Add(time.Minute), []byte(`"IDLE"`))
	if s.uploadReady() {
		t.Fatal("full report without media remained upload-ready")
	}
}

func TestX1CMediaUploadGenerationFalseTrue(t *testing.T) {
	m := gateMedia(time.Now().Add(time.Minute))
	s := gateStorage(m)
	old := s.uploadInvalidated()
	m.observeReport([]byte(`{"print":{"sdcard":false}}`), false, time.Now().Add(time.Minute), []byte(`"IDLE"`))
	select {
	case <-old:
	default:
		t.Fatal("media removal did not invalidate the generation")
	}
	m.observeReport([]byte(`{"print":{"sdcard":true}}`), false, time.Now().Add(time.Minute), []byte(`"IDLE"`))
	if !s.uploadReady() {
		t.Fatal("reinserted media was not ready")
	}
	if ch := s.uploadInvalidated(); ch == old {
		t.Fatal("media reinsertion reused an invalidated generation")
	}
}

func TestX1CMediaUploadGenerationPrintingFinished(t *testing.T) {
	m := gateMedia(time.Now().Add(time.Minute))
	s := gateStorage(m)
	old := s.uploadInvalidated()
	m.observeReport([]byte(`{"print":{"sdcard":true}}`), false, time.Now().Add(time.Minute), []byte(`"PRINTING"`))
	select {
	case <-old:
	default:
		t.Fatal("printing did not invalidate the generation")
	}
	if s.uploadReady() {
		t.Fatal("printing remained upload-ready")
	}
	m.observeReport([]byte(`{"print":{"sdcard":true}}`), false, time.Now().Add(time.Minute), []byte(`"FINISHED"`))
	if !s.uploadReady() {
		t.Fatal("finished printer did not become upload-ready")
	}
}

func TestX1CMediaUploadRetirementInvalidates(t *testing.T) {
	m := gateMedia(time.Now().Add(time.Minute))
	s := gateStorage(m)
	scope, retire := context.WithCancel(context.Background())
	s.scope = scope
	stop := context.AfterFunc(scope, m.invalidate)
	defer stop()
	old := s.uploadInvalidated()
	retire()
	select {
	case <-old:
	case <-time.After(time.Second):
		t.Fatal("retirement did not invalidate the generation")
	}
	if s.uploadReady() {
		t.Fatal("retired storage remained upload-ready")
	}
}
