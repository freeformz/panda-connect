package bambu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
)

func readyUploadStorage(done <-chan struct{}) *x1cStorage {
	s := newX1CStorage(done, "/", nil)
	s.uploadOptIn = true
	s.media = &x1cMedia{removed: make(chan struct{}), state: "FINISHED", presentUntil: time.Now().Add(2 * time.Minute)}
	return s
}

type x1cUploadContent struct {
	body        []byte
	declared    int64
	declaredSet bool
}

func (c x1cUploadContent) Size() int64 {
	if c.declaredSet {
		return c.declared
	}
	return int64(len(c.body))
}
func (c x1cUploadContent) Open(_ context.Context, offset int64) (io.ReadCloser, error) {
	if offset != 0 {
		return nil, connectorapi.ErrContentSequential
	}
	return io.NopCloser(bytes.NewReader(c.body)), nil
}

type x1cUploadFakeWriter struct {
	mu           sync.Mutex
	files        map[string][]byte
	folders      map[string]bool
	stageErr     error
	pubErr       error
	retrieveBody []byte
	retrieveHook func(string) []byte
	listHook     func(*x1cUploadFakeWriter)
	stageHook    func(*x1cUploadFakeWriter)
	stageCalls   int
	closed       chan struct{}
	closeOnce    sync.Once
}

func (w *x1cUploadFakeWriter) Close() error {
	w.closeOnce.Do(func() {
		if w.closed != nil {
			close(w.closed)
		}
	})
	return nil
}
func (w *x1cUploadFakeWriter) List(_ string, _ int64) ([]byte, error) {
	if w.listHook != nil {
		w.listHook(w)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []byte
	for name, body := range w.files {
		name = strings.TrimPrefix(name, "/")
		out = append(out, []byte(fmt.Sprintf("-rw-r--r-- 1 root root %d Jan 02 2026 %s\r\n", len(body), name))...)
	}
	for name := range w.folders {
		name = strings.TrimPrefix(name, "/")
		out = append(out, []byte(fmt.Sprintf("drwxr-xr-x 1 root root 0 Jan 02 2026 %s\r\n", name))...)
	}
	return out, nil
}
func (w *x1cUploadFakeWriter) Retrieve(path string, _ int64) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.retrieveHook != nil {
		return append([]byte(nil), w.retrieveHook(path)...), nil
	}
	if w.retrieveBody != nil {
		return append([]byte(nil), w.retrieveBody...), nil
	}
	return append([]byte(nil), w.files[path]...), nil
}
func (w *x1cUploadFakeWriter) Stage(path string, body []byte, sent func(int64)) error {
	w.stageCalls++
	if w.stageHook != nil {
		w.stageHook(w)
	}
	if w.stageErr != nil {
		return w.stageErr
	}
	w.mu.Lock()
	w.files[path] = append([]byte(nil), body...)
	w.mu.Unlock()
	sent(0)
	sent(int64(len(body) / 2))
	sent(int64(len(body)))
	return nil
}
func (w *x1cUploadFakeWriter) Publish(staged, destination string) error {
	if w.pubErr != nil {
		return w.pubErr
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.files[destination] = w.files[staged]
	delete(w.files, staged)
	return nil
}

func x1cValidUpload(t *testing.T) []byte {
	t.Helper()
	return x1cArchive(t, map[string][]byte{
		"[Content_Types].xml":    []byte("<Types/>"),
		"3D/3dmodel.model":       []byte("<model/>"),
		"_rels/.rels":            []byte("<Relationships/>"),
		"Metadata/plate_1.gcode": []byte("G1 X1\n"),
	})
}

func TestX1CTransfersSendStagesPublishesAndVerifies(t *testing.T) {
	body := x1cValidUpload(t)
	writer := &x1cUploadFakeWriter{files: map[string][]byte{}}
	s := readyUploadStorage(nil)
	tx := newX1CTransfers(s, func(context.Context) (x1cWriter, error) { return writer, nil })
	var progress []connectorapi.Progress
	err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}, Progress: func(p connectorapi.Progress) {
		progress = append(progress, p)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := writer.files["/job.gcode.3mf"]; !bytes.Equal(got, body) {
		t.Fatalf("published body differs: %d", len(got))
	}
	if len(writer.files) != 1 || len(progress) == 0 || !progress[len(progress)-1].Known {
		t.Fatalf("files/progress: %d/%+v", len(writer.files), progress)
	}
}

func TestX1CTransfersRejectsCollisionAndUnsafeDestination(t *testing.T) {
	body := x1cValidUpload(t)
	for _, name := range []string{"sdcard/job.gcode.3mf", "sdcard/other/job.gcode.3mf"} {
		writer := &x1cUploadFakeWriter{files: map[string][]byte{"/JOB.GCODE.3MF": []byte("old")}}
		s := readyUploadStorage(nil)
		tx := newX1CTransfers(s, func(context.Context) (x1cWriter, error) { return writer, nil })
		err := tx.Send(t.Context(), connectorapi.Upload{Path: name, Content: x1cUploadContent{body: body}})
		if err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
}

func TestX1CTransfersRejectsContentOverflow(t *testing.T) {
	body := x1cValidUpload(t)
	tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) {
		return &x1cUploadFakeWriter{files: map[string][]byte{}}, nil
	})
	content := x1cUploadContent{body: append(body, 'x'), declared: int64(len(body)), declaredSet: true}
	err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: content})
	if err == nil {
		t.Fatal("accepted content larger than declared size")
	}
}

func TestX1CTransfersProgressIsMonotonic(t *testing.T) {
	body := x1cValidUpload(t)
	writer := &x1cUploadFakeWriter{files: map[string][]byte{}, stageHook: func(w *x1cUploadFakeWriter) {}}
	tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) {
		return writer, nil
	})
	var got []connectorapi.Progress
	err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}, Progress: func(p connectorapi.Progress) {
		got = append(got, p)
	}})
	if err != nil {
		t.Fatal(err)
	}
	last := int64(0)
	for _, p := range got {
		if p.Sent < last || p.Sent > p.Total {
			t.Fatalf("non-monotonic progress: %+v", got)
		}
		last = p.Sent
	}
	if len(got) < 2 || !got[len(got)-1].Known || got[len(got)-1].Sent != int64(len(body)) {
		t.Fatalf("progress: %+v", got)
	}
}

func TestX1CTransfersInvalidationDisconnectCancelAndBusy(t *testing.T) {
	body := x1cValidUpload(t)
	t.Run("invalidation while waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := readyUploadStorage(nil)
			s.slot <- struct{}{}
			tx := newX1CTransfers(s, func(context.Context) (x1cWriter, error) { t.Fatal("opened while waiting"); return nil, nil })
			result := make(chan error, 1)
			go func() {
				result <- tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}})
			}()
			synctest.Wait()
			s.media.observe([]byte(`{"print":{"sdcard":false}}`), false, time.Now().Add(time.Minute))
			if err := <-result; !errors.Is(err, connectorapi.ErrTransferRefused) {
				t.Fatalf("error = %v", err)
			}
			<-s.slot
		})
	})
	t.Run("invalidation during stage", func(t *testing.T) {
		s := readyUploadStorage(nil)
		writer := &x1cUploadFakeWriter{files: map[string][]byte{}, stageHook: func(*x1cUploadFakeWriter) {
			s.media.observe([]byte(`{"print":{"sdcard":false}}`), false, time.Now().Add(time.Minute))
		}}
		tx := newX1CTransfers(s, func(context.Context) (x1cWriter, error) { return writer, nil })
		if err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}}); !errors.Is(err, connectorapi.ErrTransferRefused) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("disconnect", func(t *testing.T) {
		done := make(chan struct{})
		s := readyUploadStorage(done)
		close(done)
		tx := newX1CTransfers(s, func(context.Context) (x1cWriter, error) { t.Fatal("opened after disconnect"); return nil, nil })
		err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}})
		if !fault.HasCode(err, fault.PrinterSessionEnded.Code()) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("caller cancellation", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(t.Context())
		closed := make(chan struct{})
		started := make(chan struct{})
		writer := &x1cUploadFakeWriter{files: map[string][]byte{}, closed: closed, listHook: func(*x1cUploadFakeWriter) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-closed
		}}
		tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) { return writer, nil })
		result := make(chan error, 1)
		go func() {
			result <- tx.Send(cancelCtx, connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}})
		}()
		<-started
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("busy", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		writer := &x1cUploadFakeWriter{files: map[string][]byte{}, stageHook: func(*x1cUploadFakeWriter) { close(started); <-release }}
		tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) { return writer, nil })
		result := make(chan error, 1)
		go func() {
			result <- tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/first.gcode.3mf", Content: x1cUploadContent{body: body}})
		}()
		<-started
		err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/second.gcode.3mf", Content: x1cUploadContent{body: body}})
		if !errors.Is(err, connectorapi.ErrTransferBusy) {
			t.Fatalf("error = %v", err)
		}
		close(release)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	})
}

func TestX1CTransfersRejectsOrphanStageBeforeStage(t *testing.T) {
	body := x1cValidUpload(t)
	for _, name := range []string{
		"panda-0123456789abcdef0123456789abcdef.part",
		"PANDA-0123456789ABCDEF0123456789ABCDEF.PART. ",
	} {
		writer := &x1cUploadFakeWriter{files: map[string][]byte{"/" + name: []byte("orphan")}}
		tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) { return writer, nil })
		if err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}}); err == nil {
			t.Fatalf("accepted orphan %q", name)
		}
		if writer.stageCalls != 0 {
			t.Fatalf("staged despite orphan %q", name)
		}
	}
}

func TestX1CTransfersFinalRetrieveCatchesSameSizeCorruption(t *testing.T) {
	body := x1cValidUpload(t)
	writer := &x1cUploadFakeWriter{files: map[string][]byte{}, retrieveHook: func(path string) []byte {
		if strings.HasPrefix(path, "/job.gcode.3mf") {
			bad := append([]byte(nil), body...)
			bad[len(bad)-1] ^= 1
			return bad
		}
		return body
	}}
	tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) { return writer, nil })
	if err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}}); err == nil {
		t.Fatal("accepted same-size final corruption")
	}
}

func TestX1CTransfersCatchesDestinationRaceAndFullCard(t *testing.T) {
	body := x1cValidUpload(t)
	t.Run("destination race", func(t *testing.T) {
		calls := 0
		writer := &x1cUploadFakeWriter{files: map[string][]byte{}, listHook: func(w *x1cUploadFakeWriter) {
			calls++
			if calls == 3 {
				w.files["/JOB.GCODE.3MF"] = []byte("race")
			}
		}}
		tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) { return writer, nil })
		if err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}}); err == nil {
			t.Fatal("destination race was accepted")
		}
	})
	t.Run("full", func(t *testing.T) {
		files := make(map[string][]byte, x1cMaxEntries)
		for i := range x1cMaxEntries {
			files[fmt.Sprintf("/%03d.gcode.3mf", i)] = []byte("x")
		}
		writer := &x1cUploadFakeWriter{files: files}
		tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) { return writer, nil })
		if err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}}); err == nil {
			t.Fatal("full card accepted upload")
		}
	})
}

func TestX1CTransfersRejectsWrongRetrieveAndPublishFailure(t *testing.T) {
	body := x1cValidUpload(t)
	for _, test := range []struct {
		name string
		make func(*x1cUploadFakeWriter)
		want error
	}{
		{name: "wrong retrieve", make: func(w *x1cUploadFakeWriter) { w.retrieveBody = []byte("wrong") }, want: connectorapi.ErrTransferFailed},
		{name: "publish", make: func(w *x1cUploadFakeWriter) { w.pubErr = errors.New("rename failed") }, want: connectorapi.ErrTransferFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := &x1cUploadFakeWriter{files: map[string][]byte{}}
			test.make(writer)
			tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) {
				return writer, nil
			})
			err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}})
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestX1CTransfersRejectsMissingFinalEntry(t *testing.T) {
	body := x1cValidUpload(t)
	calls := 0
	writer := &x1cUploadFakeWriter{files: map[string][]byte{}, listHook: func(w *x1cUploadFakeWriter) {
		calls++
		if calls == 4 {
			delete(w.files, "/job.gcode.3mf")
		}
	}}
	tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) { return writer, nil })
	if err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}}); err == nil {
		t.Fatal("missing final entry was accepted")
	}
}

func TestX1CTransfersRejectsMalformedAndStageFailure(t *testing.T) {
	for _, test := range []struct {
		name     string
		body     []byte
		stageErr error
		wantFail bool
	}{
		{name: "malformed", body: []byte("not a zip")},
		{name: "stage", body: x1cValidUpload(t), stageErr: errors.New("stage failed"), wantFail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := &x1cUploadFakeWriter{files: map[string][]byte{}, stageErr: test.stageErr}
			tx := newX1CTransfers(readyUploadStorage(nil), func(context.Context) (x1cWriter, error) {
				return writer, nil
			})
			err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: test.body}})
			if err == nil {
				t.Fatal("accepted invalid upload")
			}
			if test.wantFail && !errors.Is(err, connectorapi.ErrTransferFailed) {
				t.Fatalf("error = %v, want transfer failure", err)
			}
		})
	}
}

func TestX1CUploadStaleDuringStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := x1cValidUpload(t)
		s := readyUploadStorage(nil)
		started, closed := make(chan struct{}), make(chan struct{})
		writer := &x1cUploadFakeWriter{files: map[string][]byte{}, closed: closed, stageHook: func(*x1cUploadFakeWriter) {
			close(started)
			<-closed
		}}
		tx := newX1CTransfers(s, func(context.Context) (x1cWriter, error) { return writer, nil })
		result := make(chan error, 1)
		go func() {
			result <- tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}})
		}()
		<-started
		time.Sleep(time.Minute)
		s.media.observe([]byte(`{"print":{"sdcard":true}}`), false, time.Now().Add(2*time.Minute))
		time.Sleep(90 * time.Second)
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("positive card report did not extend upload deadline")
		default:
		}
		s.media.observe([]byte(`{"print":{"msg":1}}`), false, time.Now().Add(2*time.Minute))
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case err := <-result:
			if err == nil || writer.files["/job.gcode.3mf"] != nil {
				t.Fatal("published after card report expired")
			}
		default:
			t.Fatal("omitted report kept a blocked upload alive")
		}
	})
}
