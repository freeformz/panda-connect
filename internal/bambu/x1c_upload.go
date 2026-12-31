package bambu

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/skaronator/panda-connect/internal/ftps"
	"github.com/skaronator/panda-connect/internal/x1cupload"
)

const (
	x1cUploadTimeout        = 10 * time.Minute
	x1cUploadListingReserve = 512
)

// x1cWriter is the writable X1C FTPS surface. Stage writes a temporary file and
// reports the absolute number of bytes sent. Publish renames it.
type x1cWriter interface {
	x1cReader
	Stage(path string, body []byte, sent func(int64)) error
	Publish(staged, destination string) error
}

type x1cTransfers struct {
	storage *x1cStorage
	open    func(context.Context) (x1cWriter, error)
}

func newX1CTransfers(storage *x1cStorage, open func(context.Context) (x1cWriter, error)) *x1cTransfers {
	return &x1cTransfers{storage: storage, open: open}
}

// One admission gate covers all X1C storage sessions in this module. In
// particular, a second session cannot interleave a stage and publish.
var x1cUploadAdmission = make(chan struct{}, 1)

func (t *x1cTransfers) Send(caller context.Context, up connectorapi.Upload) error {
	if err := caller.Err(); err != nil {
		return err
	}
	if t == nil || t.storage == nil || t.open == nil {
		return connectorapi.ErrNoTransfers
	}
	name, err := x1cUploadDestination(up.Path)
	if err != nil {
		return err
	}
	if up.Content == nil {
		return connectorapi.ErrTransferRefused
	}
	total := up.Content.Size()
	if total <= 0 || total > x1cupload.MaxBytes {
		return connectorapi.ErrTransferRefused
	}
	select {
	case x1cUploadAdmission <- struct{}{}:
		defer func() { <-x1cUploadAdmission }()
	default:
		return connectorapi.ErrTransferBusy
	}

	ctx, cancel := context.WithTimeout(caller, x1cUploadTimeout)
	defer cancel()
	// Capture one invalidation generation before checking readiness. A later
	// media generation must interrupt every boundary of this transaction.
	invalidated := t.storage.uploadInvalidated()
	// STOPPED rests on one full report and the deltas since. Require a new one before writing over a failed job. The
	// generation is already held, so a revocation or another job during the refresh refuses the upload.
	if t.storage.media.stopped() {
		if t.storage.refreshUpload == nil || t.storage.refreshUpload(ctx) != nil {
			return connectorapi.ErrTransferRefused
		}
	}
	if err := x1cUploadReady(ctx, t.storage, invalidated); err != nil {
		return err
	}
	// Do not finish a blocked STOR or rename on stale telemetry. Only an explicit positive report can extend the
	// deadline. A gap between positives closes invalidated even if the watcher has not run yet.
	go func() {
		defer cancel()
		for {
			_, _, until := t.storage.media.snapshot()
			if !until.After(time.Now()) {
				return
			}
			select {
			case <-invalidated:
				return
			case <-t.storage.done:
				return
			case <-ctx.Done():
				return
			case <-time.After(time.Until(until)):
			}
		}
	}()
	if err := x1cAcquireX1CSlot(ctx, t.storage.slot); err != nil {
		return x1cUploadStopError(ctx, err, invalidated, t.storage.done)
	}
	defer func() { <-t.storage.slot }()
	if err := x1cUploadReady(ctx, t.storage, invalidated); err != nil {
		return err
	}

	writer, err := t.open(ctx)
	if err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, false)
	}
	closeWriter := sync.OnceFunc(func() { _ = writer.Close() })
	stopClose := context.AfterFunc(ctx, closeWriter)
	defer func() {
		stopClose()
		closeWriter()
	}()

	entries, err := x1cListRootLimit(writer, x1cMaxListingBytes-x1cUploadListingReserve)
	if err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, false)
	}
	destination := "/" + name
	staged, err := x1cUploadStageName()
	if err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, false)
	}
	if err := x1cUploadPreflight(entries, name, staged); err != nil {
		return err
	}

	body, progress, err := x1cReadUpload(ctx, up, total)
	if err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, false)
	}
	if err := x1cUploadReady(ctx, t.storage, invalidated); err != nil {
		return err
	}
	if err := x1cupload.Validate(ctx, body); err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, false)
	}
	if err := x1cUploadReady(ctx, t.storage, invalidated); err != nil {
		return err
	}
	x1cUploadProgress(up.Progress, progress)
	if err := writer.Stage(staged, body, func(sent int64) {
		if sent < progress.Sent {
			sent = progress.Sent
		}
		if sent > total {
			sent = total
		}
		progress.Sent = sent
		x1cUploadProgress(up.Progress, progress)
	}); err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, true)
	}
	if err := x1cUploadStop(ctx, invalidated, t.storage.done); err != nil {
		return err
	}
	entries, err = x1cListRoot(writer)
	if err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, true)
	}
	if err := x1cVerifyStaged(ctx, writer, entries, staged, body); err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, true)
	}
	if err := x1cUploadReady(ctx, t.storage, invalidated); err != nil {
		return err
	}
	// This is deliberately a fresh, unfiltered LIST immediately before the
	// rename; the initial collision check is not sufficient.
	entries, err = x1cListRoot(writer)
	if err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, true)
	}
	if err := x1cUploadReady(ctx, t.storage, invalidated); err != nil {
		return err
	}
	if !x1cVerifyStagedMetadata(entries, staged, int64(len(body))) {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, true)
	}
	if err := x1cUploadPreflightAfterStage(entries, name, staged); err != nil {
		return err
	}
	if err := writer.Publish(staged, destination); err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, true)
	}
	entries, err = x1cListRoot(writer)
	if err != nil {
		return x1cUploadFailure(ctx, invalidated, t.storage.done, true)
	}
	if err := x1cUploadStop(ctx, invalidated, t.storage.done); err != nil {
		return err
	}
	if !x1cUploadFinalListing(entries, name, staged, total) {
		return connectorapi.TransferNotOnStorage.New("uploaded file could not be verified")
	}
	got, err := writer.Retrieve(destination, total+1)
	if err != nil || !bytes.Equal(got, body) {
		return connectorapi.TransferNotOnStorage.New("uploaded file could not be verified")
	}
	if err := x1cUploadStop(ctx, invalidated, t.storage.done); err != nil {
		return err
	}
	progress.Sent = total
	progress.Known = true
	progress.Received = total
	x1cUploadProgress(up.Progress, progress)
	return nil
}

func x1cUploadDestination(p string) (string, error) {
	remote, err := storagePath(p, false)
	if err != nil {
		return "", err
	}
	name := strings.TrimPrefix(remote, "/")
	if strings.Contains(name, "/") || !x1cupload.ValidName(name) {
		return "", connectorapi.PathNotAllowed.New("upload destination is not allowed")
	}
	return name, nil
}

func x1cUploadStageName() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "/panda-" + hex.EncodeToString(random[:]) + ".part", nil
}

func x1cAcquireX1CSlot(ctx context.Context, slot chan struct{}) error {
	if slot == nil {
		return connectorapi.ErrTransferRefused
	}
	select {
	case slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func x1cUploadReady(ctx context.Context, s *x1cStorage, invalidated <-chan struct{}) error {
	if err := x1cUploadStop(ctx, invalidated, s.done); err != nil {
		return err
	}
	if !s.uploadReady() {
		return connectorapi.ErrTransferRefused
	}
	return nil
}

func x1cUploadStop(ctx context.Context, invalidated, done <-chan struct{}) error {
	select {
	case <-invalidated:
		return connectorapi.ErrTransferRefused
	default:
	}
	select {
	case <-done:
		return fault.PrinterSessionEnded.New("printer disconnected")
	default:
	}
	return ctx.Err()
}

func x1cUploadStopError(ctx context.Context, err error, invalidated, done <-chan struct{}) error {
	if stopped := x1cUploadStop(ctx, invalidated, done); stopped != nil {
		return stopped
	}
	return err
}

func x1cUploadFailure(ctx context.Context, invalidated, done <-chan struct{}, started bool) error {
	if stopped := x1cUploadStop(ctx, invalidated, done); stopped != nil {
		return stopped
	}
	if !started {
		return connectorapi.ErrTransferRefused
	}
	return errors.Join(connectorapi.ErrTransferFailed, x1cRefused("printer storage operation failed"))
}

func x1cUploadOrphan(name string) bool {
	name = strings.ToLower(strings.TrimRight(name, ". "))
	if len(name) != len("panda-")+32+len(".part") ||
		!strings.HasPrefix(name, "panda-") || !strings.HasSuffix(name, ".part") {
		return false
	}
	for _, c := range name[len("panda-") : len(name)-len(".part")] {
		if c < '0' || c > 'f' || (c > '9' && c < 'a') {
			return false
		}
	}
	return true
}

func x1cUploadAlias(a, b string) bool {
	trim := func(s string) string {
		s = strings.TrimRight(s, ". ")
		s = strings.TrimLeft(s, ".")
		return s
	}
	return strings.EqualFold(trim(a), trim(b))
}

func x1cUploadPreflight(entries []ftps.UnixEntry, name, staged string) error {
	if len(entries) >= x1cMaxEntries {
		return connectorapi.ErrTransferRefused
	}
	for _, entry := range entries {
		if x1cUploadOrphan(entry.Name) {
			return connectorapi.ErrTransferRefused
		}
	}
	if err := x1cUploadCollision(entries, name, ""); err != nil {
		return err
	}
	return x1cUploadCollision(entries, strings.TrimPrefix(staged, "/"), "")
}

func x1cUploadPreflightAfterStage(entries []ftps.UnixEntry, name, staged string) error {
	if len(entries) > x1cMaxEntries {
		return connectorapi.ErrTransferRefused
	}
	return x1cUploadCollision(entries, name, strings.TrimPrefix(staged, "/"))
}

func x1cUploadCollision(entries []ftps.UnixEntry, name, ignore string) error {
	for _, entry := range entries {
		if ignore != "" && entry.Name == ignore {
			continue
		}
		if x1cUploadAlias(entry.Name, name) {
			return connectorapi.ErrTransferRefused
		}
	}
	return nil
}

func x1cVerifyStaged(ctx context.Context, r x1cReader, entries []ftps.UnixEntry, staged string, body []byte) error {
	if !x1cVerifyStagedMetadata(entries, staged, int64(len(body))) {
		return errors.New("staged file could not be verified")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	got, err := r.Retrieve(staged, int64(len(body))+1)
	if err != nil || !bytes.Equal(got, body) {
		return errors.New("staged file content could not be verified")
	}
	return nil
}

func x1cVerifyStagedMetadata(entries []ftps.UnixEntry, staged string, size int64) bool {
	name := strings.TrimPrefix(staged, "/")
	entry, matches := ftps.LookupUnixEntry(entries, name)
	return matches == 1 && !entry.Folder() && !entry.Special() && entry.Size == size
}

func x1cUploadFinalListing(entries []ftps.UnixEntry, name, staged string, size int64) bool {
	entry, matches := ftps.LookupUnixEntry(entries, name)
	if matches != 1 || entry.Folder() || entry.Special() || entry.Size != size || entry.Name != name {
		return false
	}
	for _, e := range entries {
		if x1cUploadAlias(e.Name, strings.TrimPrefix(staged, "/")) {
			return false
		}
	}
	return true
}

func x1cReadUpload(ctx context.Context, up connectorapi.Upload, total int64) ([]byte, connectorapi.Progress, error) {
	progress := connectorapi.Progress{Total: total}
	reader, err := up.Content.Open(ctx, 0)
	if err != nil {
		return nil, progress, err
	}
	closeReader := sync.OnceFunc(func() { _ = reader.Close() })
	stop := context.AfterFunc(ctx, closeReader)
	defer func() {
		stop()
		closeReader()
	}()
	body := make([]byte, 0, total)
	buf := make([]byte, 64<<10)
	noProgress := 0
	for int64(len(body)) < total {
		if err := ctx.Err(); err != nil {
			return nil, progress, err
		}
		want := min(int64(len(buf)), total-int64(len(body)))
		n, readErr := reader.Read(buf[:want])
		if n > 0 {
			body = append(body, buf[:n]...)
			noProgress = 0
		} else {
			noProgress++
		}
		if readErr != nil {
			if readErr == io.EOF && int64(len(body)) == total {
				break
			}
			return nil, progress, io.ErrUnexpectedEOF
		}
		if noProgress >= 3 {
			return nil, progress, io.ErrNoProgress
		}
	}
	var extra [1]byte
	for tries := 0; tries < 3; tries++ {
		n, readErr := reader.Read(extra[:])
		if n > 0 {
			return nil, progress, errors.New("upload content exceeds declared size")
		}
		if readErr == io.EOF {
			return body, progress, nil
		}
		if readErr != nil {
			return nil, progress, readErr
		}
	}
	return nil, progress, io.ErrNoProgress
}

func x1cUploadProgress(report func(connectorapi.Progress), progress connectorapi.Progress) {
	if report != nil {
		report(progress)
	}
}
