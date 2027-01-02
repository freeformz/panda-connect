package ftps

import (
	"context"
	"crypto/tls"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skaronator/panda-connect/internal/x1cupload"
)

func TestX1CWriterStageAndPublish(t *testing.T) {
	f := newX1CFake(t).start(t)
	w, err := OpenX1CWriter(x1cContext(t), f.address, f.pin, x1cTestCode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	path := "/panda-" + strings.Repeat("a", 32) + ".part"
	body := []byte(strings.Repeat("x", 128<<10+17))
	var progress []int64
	if err := w.Stage(path, body, func(sent int64) { progress = append(progress, sent) }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(progress, []int64{64 << 10, 128 << 10, int64(len(body))}) {
		t.Fatalf("progress = %v", progress)
	}
	if err := w.Publish(path, "/job.gcode.3mf"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	got := slices.Clone(f.stored["/job.gcode.3mf"])
	f.mu.Unlock()
	if !slices.Equal(got, body) {
		t.Fatalf("stored %d bytes, want %d", len(got), len(body))
	}
	if err := w.Publish(path, "/job.gcode.3mf"); err == nil {
		t.Fatal("repeated publish succeeded")
	} else {
		requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	}
	if err := w.Stage("/panda-"+strings.Repeat("b", 32)+".part", []byte("again"), nil); err == nil {
		t.Fatal("repeated stage succeeded")
	} else {
		requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	}
	want := []string{
		"USER bblp", "PASS " + x1cTestCode, "PBSZ 0", "PROT P", "TYPE I",
		"EPSV", "STOR " + path, "RNFR " + path, "RNTO /job.gcode.3mf",
	}
	if got := f.sent(); !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestX1CWriterFullStageAndPinMismatch(t *testing.T) {
	f := newX1CFake(t).start(t)
	w, err := OpenX1CWriter(x1cContext(t), f.address, f.pin, x1cTestCode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	path := "/panda-" + strings.Repeat("e", 32) + ".part"
	if err := w.Stage(path, make([]byte, x1cupload.MaxBytes), nil); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	got := len(f.stored[path])
	f.mu.Unlock()
	if got != x1cupload.MaxBytes {
		t.Fatalf("stored %d bytes, want %d", got, x1cupload.MaxBytes)
	}

	bad := newX1CFake(t).start(t)
	_, err = OpenX1CWriter(x1cContext(t), bad.address, strings.Repeat("0", 64), x1cTestCode)
	requireX1CError(t, err, X1CStageTLS, 0, ErrX1CPinMismatch)
	if got := bad.sent(); len(got) != 0 {
		t.Fatalf("commands after pin mismatch: %q", got)
	}
}

func TestX1CWriterRejectsUnsafeRequests(t *testing.T) {
	f := newX1CFake(t).start(t)
	w, err := OpenX1CWriter(x1cContext(t), f.address, f.pin, x1cTestCode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	before := len(f.sent())
	for _, path := range []string{
		"", "/panda-a.part", "/panda-" + strings.Repeat("A", 32) + ".part", "/panda-" + strings.Repeat("a", 32) + ".part/",
	} {
		err := w.Stage(path, []byte("x"), nil)
		requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	}
	for _, body := range [][]byte{nil, make([]byte, 16<<20+1)} {
		err := w.Stage("/panda-"+strings.Repeat("a", 32)+".part", body, nil)
		requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	}
	for _, destination := range []string{
		"job.gcode.3mf", "/job.gcode.3mf/", "/job.gcode.3mf/other", "/job.3mf", "/job.GCODE.3MF",
	} {
		err := w.Publish("/panda-"+strings.Repeat("a", 32)+".part", destination)
		requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	}
	if got := len(f.sent()); got != before {
		t.Fatalf("unsafe requests sent %d commands", got-before)
	}
}

func TestX1CWriterRequiresStagedFile(t *testing.T) {
	f := newX1CFake(t).start(t)
	w, err := OpenX1CWriter(x1cContext(t), f.address, f.pin, x1cTestCode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	path := "/panda-" + strings.Repeat("b", 32) + ".part"
	err = w.Publish(path, "/job.gcode.3mf")
	requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	if got := len(f.sent()); got != 5 {
		t.Fatalf("publish without stage sent %d commands", got-5)
	}
}

func TestX1CWriterTransferAndRenameFailuresClose(t *testing.T) {
	path := "/panda-" + strings.Repeat("c", 32) + ".part"
	for name, configure := range map[string]func(*x1cFake){
		"store completion": func(f *x1cFake) { f.finals["STOR "+path] = "426 aborted" },
		"rename from":      func(f *x1cFake) { f.replies["RNFR"] = "550 denied" },
		"rename to":        func(f *x1cFake) { f.replies["RNTO"] = "553 denied" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newX1CFake(t)
			configure(f)
			f.start(t)
			w, err := OpenX1CWriter(x1cContext(t), f.address, f.pin, x1cTestCode)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = w.Close() }()
			if name == "store completion" {
				err = w.Stage(path, []byte("body"), nil)
				requireX1CError(t, err, X1CStageCompletion, 426, nil)
				_, err = w.List("/", 1024)
				requireX1CError(t, err, X1CStageRequest, 0, ErrX1CClosed)
				return
			}
			if err := w.Stage(path, []byte("body"), nil); err != nil {
				t.Fatal(err)
			}
			err = w.Publish(path, "/job.gcode.3mf")
			wantReply := 550
			if name == "rename to" {
				wantReply = 553
			}
			requireX1CError(t, err, X1CStageCommand, wantReply, nil)
			_, err = w.List("/", 1024)
			requireX1CError(t, err, X1CStageRequest, 0, ErrX1CClosed)
		})
	}
}

func TestX1CWriterStoreRejectionCloses(t *testing.T) {
	f := newX1CFake(t)
	f.replies["STOR"] = "552 denied"
	f.start(t)
	w, err := OpenX1CWriter(x1cContext(t), f.address, f.pin, x1cTestCode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	path := "/panda-" + strings.Repeat("f", 32) + ".part"
	err = w.Stage(path, []byte("body"), nil)
	requireX1CError(t, err, X1CStageCommand, 552, nil)
	_, err = w.List("/", 1024)
	requireX1CError(t, err, X1CStageRequest, 0, ErrX1CClosed)
}

func TestX1CWriterRefusesUnresumedStoreData(t *testing.T) {
	f := newX1CFake(t)
	f.dataTLS = &tls.Config{Certificates: f.config.Certificates, MaxVersion: tls.VersionTLS12, SessionTicketsDisabled: true}
	f.storRead = make(chan x1cStoreRead, 1)
	f.start(t)
	w, err := OpenX1CWriter(x1cContext(t), f.address, f.pin, x1cTestCode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	path := "/panda-" + strings.Repeat("1", 32) + ".part"
	err = w.Stage(path, []byte("must not send"), nil)
	requireX1CError(t, err, X1CStageDataTLS, 0, ErrX1CNotResumed)
	// The fake still completes the handshake and reads to EOF, possibly after Stage returns. Wait for that read.
	// An empty read is expected; any payload, or a connection cut inside a TLS record, is a failure.
	select {
	case got := <-f.storRead:
		if len(got.body) != 0 || got.err != nil {
			t.Fatalf("STOR read %d bytes without a resumed TLS session, error %v", len(got.body), got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fake never finished reading the STOR data connection")
	}
	_, err = w.List("/", 1024)
	requireX1CError(t, err, X1CStageRequest, 0, ErrX1CClosed)
}

func TestX1CWriterInterruptsStage(t *testing.T) {
	for _, how := range []string{"cancel", "deadline", "close"} {
		t.Run(how, func(t *testing.T) {
			f := newX1CFake(t)
			f.stallAt = "completion"
			f.start(t)
			ctx, cancel := context.WithCancel(x1cContext(t))
			want := context.Canceled
			if how == "deadline" {
				ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				want = context.DeadlineExceeded
			}
			defer cancel()
			w, err := OpenX1CWriter(ctx, f.address, f.pin, x1cTestCode)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = w.Close() }()
			result := make(chan error, 1)
			go func() {
				result <- w.Stage("/panda-"+strings.Repeat("d", 32)+".part", []byte("body"), nil)
			}()
			select {
			case <-f.stalled:
			case <-time.After(5 * time.Second):
				t.Fatal("stage never reached completion")
			}
			if how == "cancel" {
				cancel()
			} else if how == "close" {
				_ = w.Close()
			}
			select {
			case err := <-result:
				var failure *X1CError
				if !errors.As(err, &failure) || failure.Err != want && !(how == "close" && failure.Err == ErrX1CClosed) {
					t.Fatalf("error = %v, want cause %v", err, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stage was not interrupted")
			}
		})
	}
}
