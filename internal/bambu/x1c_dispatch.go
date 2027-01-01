package bambu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/skaronator/panda-connect/internal/ftps"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
	"github.com/skaronator/panda-connect/internal/x1cpreview"
	"github.com/skaronator/panda-connect/internal/x1cupload"
)

const dispatchReviewLifetime = 2 * time.Minute

var errDispatchRefused = errors.New("print review or start refused")

// Dispatch deliberately isn't a driver verb. The stock queue cannot attest to a reviewed physical bed,
// selected source mapping or current operator. Only the authenticated Panda routes call these methods.
var _ x1cdispatch.Dispatcher = (*X1CMonitor)(nil)

type x1cDispatchRegistry struct {
	journal  *x1cdispatch.Journal
	mu       sync.Mutex
	sessions map[*Session]*dispatchSession
}

type dispatchSession struct {
	s       *Session
	storage *x1cStorage
	// Only a request holding x1cUploadAdmission may inspect or replace this one outstanding review.
	review *dispatchReview
}

type dispatchReview struct {
	principal, device, revision string
	stoppedJob                  string
	epoch, generation           uint64
	expires                     time.Time
	invalidated                 <-chan struct{}
	file                        x1cdispatch.Review
}

// UseDispatchData must be called with the host's data grant before Connect. Never use a temporary
// directory or volatile journal as a fallback if dispatch was enabled without its durable grant.
func (d *X1CMonitor) UseDispatchData(dir string) error {
	if !d.allowPrintDispatch {
		return nil
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return InvalidConfig.New("invalid module data grant")
	}
	journal, err := x1cdispatch.NewJournal(dir)
	if err != nil {
		return InvalidConfig.New("print dispatch needs durable module data")
	}
	d.dispatch.journal = journal
	d.dispatch.sessions = make(map[*Session]*dispatchSession)
	return nil
}

func (r *x1cDispatchRegistry) register(s *Session, storage *x1cStorage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions[s] = &dispatchSession{s: s, storage: storage}
	context.AfterFunc(s.life, func() {
		r.mu.Lock()
		delete(r.sessions, s)
		r.mu.Unlock()
	})
}

func (r *x1cDispatchRegistry) lookup(serial string) *dispatchSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found *dispatchSession
	for s, active := range r.sessions {
		if s.serial != serial || s.life.Err() != nil || s.x1cScope.Err() != nil {
			continue
		}
		if found != nil {
			return nil
		}
		found = active
	}
	return found
}

// Both phases exclude uploads, controls and other starts. Never queue a start for a busy or disconnected printer.
func (d *X1CMonitor) withDispatch(ctx context.Context, t x1cdispatch.Target, fn func(context.Context, *dispatchSession) error) error {
	if !d.allowPrintDispatch || d.dispatch.journal == nil || t.Principal == "" || t.Serial == "" ||
		t.DeviceID == "" || t.Epoch == 0 || t.Recheck == nil || ctx.Err() != nil {
		return errDispatchRefused
	}
	select {
	case x1cUploadAdmission <- struct{}{}:
		defer func() { <-x1cUploadAdmission }()
	default:
		return errDispatchRefused
	}
	active := d.dispatch.lookup(t.Serial)
	if active == nil {
		return errDispatchRefused
	}
	select {
	case active.s.controlLock <- struct{}{}:
		defer func() { <-active.s.controlLock }()
	default:
		return errDispatchRefused
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	stop := context.AfterFunc(active.s.life, cancel)
	defer stop()
	retire := context.AfterFunc(d.cameraScope, cancel)
	defer retire()
	if pending, err := d.dispatch.journal.Pending(t.Serial); err != nil || pending {
		return x1cdispatch.ErrUncertain
	}
	return fn(ctx, active)
}

// Review retrieves the complete artifact on explicit request. No archive, personal name or operator
// identifier is retained on disk. Only one short-lived review can be confirmed for this session.
func (d *X1CMonitor) Review(ctx context.Context, t x1cdispatch.Target, path string) (x1cdispatch.Review, error) {
	name, ok := strings.CutPrefix(path, "/sdcard/")
	if !ok || !x1cupload.ValidName(name) {
		return x1cdispatch.Review{}, errDispatchRefused
	}
	var result x1cdispatch.Review
	err := d.withDispatch(ctx, t, func(ctx context.Context, a *dispatchSession) error {
		a.review = nil
		body, inv, generation, invalidated, err := a.read(ctx, name)
		if err != nil || !a.s.dispatch.matchesStopped(generation, t.StoppedDeviceJob) {
			return errDispatchRefused
		}
		slice, err := x1cdispatch.Inspect(ctx, body)
		if err != nil || slice.Nozzle != inv.Nozzle || len(inv.Sources) == 0 {
			return errDispatchRefused
		}
		digest := sha256.Sum256(body)
		// Taken from the bytes just hashed, before the recheck so that decoding cannot widen its window.
		thumbnail := x1cpreview.Thumbnail(body, slice.Plate)
		if !t.Recheck(ctx) || d.dispatch.lookup(t.Serial) != a || ctx.Err() != nil {
			return errDispatchRefused
		}
		token := newControlToken()
		if token == "" {
			return errDispatchRefused
		}
		result = x1cdispatch.Review{Token: token, Path: path, SHA256: hex.EncodeToString(digest[:]), Size: int64(len(body)),
			Slice: slice, Sources: slices.Clone(inv.Sources), Thumbnail: thumbnail}
		stored := result
		stored.Slice.Filaments = slices.Clone(slice.Filaments)
		stored.Sources = slices.Clone(result.Sources)
		stored.Thumbnail = slices.Clone(result.Thumbnail)
		a.review = &dispatchReview{principal: t.Principal, device: t.DeviceID, epoch: t.Epoch, revision: inv.Revision,
			stoppedJob: t.StoppedHostJob,
			generation: generation, invalidated: invalidated, expires: time.Now().Add(dispatchReviewLifetime), file: stored}
		return nil
	})
	return result, err
}

// Start consumes an explicit, operator-bound confirmation. A reservation survives lost responses, disconnects,
// crashes and ambiguous outcomes. It is cleared only after an acknowledged new job with matching telemetry.
func (d *X1CMonitor) Start(ctx context.Context, t x1cdispatch.Target, request x1cdispatch.Start) (x1cdispatch.Result, error) {
	var result x1cdispatch.Result
	err := d.withDispatch(ctx, t, func(ctx context.Context, a *dispatchSession) error {
		r := a.review
		if t.ConfirmJob == nil || r == nil || request.Confirm != "start" || r.principal != t.Principal || r.device != t.DeviceID || r.epoch != t.Epoch ||
			request.Token != r.file.Token || request.SHA256 != r.file.SHA256 || request.Plate != r.file.Slice.Plate ||
			request.Options == nil {
			return errDispatchRefused
		}
		a.review = nil
		options := *request.Options
		if !time.Now().Before(r.expires) || r.stoppedJob != t.StoppedHostJob || r.invalidated != a.storage.uploadInvalidated() {
			return errDispatchRefused
		}
		name := strings.TrimPrefix(r.file.Path, "/sdcard/")
		body, inv, generation, invalidated, err := a.read(ctx, name)
		if err != nil || generation != r.generation || inv.Revision != r.revision || invalidated != r.invalidated ||
			int64(len(body)) != r.file.Size || !a.s.dispatch.matchesStopped(generation, t.StoppedDeviceJob) {
			return errDispatchRefused
		}
		digest := sha256.Sum256(body)
		if hex.EncodeToString(digest[:]) != r.file.SHA256 {
			return errDispatchRefused
		}
		mapping, err := x1cdispatch.Map(r.file.Slice, inv, request.Selections)
		if err != nil || !t.Recheck(ctx) || ctx.Err() != nil || d.dispatch.lookup(t.Serial) != a ||
			!time.Now().Before(r.expires) || !a.storage.media.uploadReady() || invalidated != a.storage.uploadInvalidated() {
			return errDispatchRefused
		}
		if err = d.dispatch.journal.Reserve(t.Serial, request.Token, r.file.SHA256); err != nil {
			return x1cdispatch.ErrUncertain
		}
		// The durable write may have blocked. Recheck after it; a withdrawal cannot re-arm a reserved token.
		if !t.Recheck(ctx) || d.dispatch.lookup(t.Serial) != a || !a.storage.media.uploadReady() ||
			!time.Now().Before(r.expires) || invalidated != a.storage.uploadInvalidated() || ctx.Err() != nil {
			return x1cdispatch.ErrUncertain
		}
		confirmed, err := a.s.dispatch.publish(ctx, a.s, generation, name, request.Plate, mapping, options)
		if err != nil || confirmed.JobID == "" || !t.ConfirmJob(ctx, confirmed.JobID) ||
			d.dispatch.journal.Confirm(t.Serial, request.Token, confirmed.JobID) != nil {
			return x1cdispatch.ErrUncertain
		}
		result = confirmed
		result.Thumbnail = slices.Clone(r.file.Thumbnail)
		return nil
	})
	return result, err
}

// Require a full pushall on both sides of the pinned FTPS read. Neither a directory timestamp nor
// a matching filename proves identity. A changed generation cannot be revived by changing it back.
func (a *dispatchSession) read(ctx context.Context, name string) ([]byte, x1cdispatch.Inventory, uint64, <-chan struct{}, error) {
	var empty x1cdispatch.Inventory
	if result, err := a.s.refresh(ctx); err != nil || !result.OK {
		return nil, empty, 0, nil, errDispatchRefused
	}
	invalidated := a.storage.uploadInvalidated()
	before, generation, err := a.s.dispatch.snapshot()
	if err != nil || generation == 0 || !a.storage.media.uploadReady() {
		return nil, empty, 0, nil, errDispatchRefused
	}
	var body []byte
	err = a.storage.operate(ctx, func(reader x1cReader, interrupted func() error) error {
		entry, err := dispatchEntry(reader, name)
		if err != nil || interrupted() != nil {
			return errDispatchRefused
		}
		body, err = reader.Retrieve("/"+name, entry.Size+1)
		if err != nil || int64(len(body)) != entry.Size || interrupted() != nil {
			return errDispatchRefused
		}
		again, err := dispatchEntry(reader, name)
		if err != nil || entry != again {
			return errDispatchRefused
		}
		return nil
	})
	if err != nil {
		return nil, empty, 0, nil, errDispatchRefused
	}
	if result, err := a.s.refresh(ctx); err != nil || !result.OK {
		return nil, empty, 0, nil, errDispatchRefused
	}
	after, current, err := a.s.dispatch.snapshot()
	if err != nil || current != generation || before.Revision != after.Revision || invalidated != a.storage.uploadInvalidated() ||
		!a.storage.media.uploadReady() {
		return nil, empty, 0, nil, errDispatchRefused
	}
	return body, after, current, invalidated, nil
}

func dispatchEntry(reader x1cReader, name string) (ftps.UnixEntry, error) {
	entries, err := x1cListRoot(reader)
	if err != nil {
		return ftps.UnixEntry{}, errDispatchRefused
	}
	var found ftps.UnixEntry
	for _, entry := range entries {
		if x1cUploadOrphan(entry.Name) {
			return ftps.UnixEntry{}, errDispatchRefused
		}
		if !x1cUploadAlias(entry.Name, name) {
			continue
		}
		if entry.Name != name || found.Name != "" || entry.Folder() || entry.Special() || entry.Size <= 0 || entry.Size > x1cupload.MaxBytes {
			return ftps.UnixEntry{}, errDispatchRefused
		}
		found = entry
	}
	if found.Name == "" {
		return ftps.UnixEntry{}, errDispatchRefused
	}
	return found, nil
}
