package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/skaronator/panda-connect/internal/ftps"
	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

const (
	x1cMaxDepth        = 8 // For raw job path validation only. Storage never descends below the root.
	x1cMaxEntries      = ftps.X1CMaxListingEntries
	x1cMaxListingBytes = ftps.X1CMaxListingBytes
	x1cMaxReplyBytes   = 768 << 10 // JSON with base64, leaving room in the 1 MiB wire frame.
)

// x1cReader is the printer surface for browsing and verification. Paths are absolute. List returns Unix LIST records
// for one directory and Retrieve the bytes of one file. Both return at most limit bytes, cutting or
// refusing a longer source. Close must be safe to call while List or Retrieve is running and must unblock them.
type x1cReader interface {
	List(path string, limit int64) ([]byte, error)
	Retrieve(path string, limit int64) ([]byte, error)
	Close() error
}

// Only explicit confirmation from the printer means no card is inserted, never an FTPS error or empty LIST.
var errX1CMediaAbsent = errors.New("x1c storage media is absent")

// x1cMedia tracks card reports and the safe state for uploads. True and unknown both need an FTPS probe for reads.
// A stale negative can no longer confirm absence, but an empty LIST cannot establish that a card returned either.
// Closing removed invalidates pending and active reads even if a new card arrives before the readers wake up.
type x1cMedia struct {
	mu           sync.Mutex
	absentUntil  time.Time
	presentUntil time.Time
	removed      chan struct{}
	unsafe       chan struct{}
	state        string
}

// observe receives only accepted status reports. Omitted deltas neither clear nor refresh an earlier report.
func (m *x1cMedia) observe(frame []byte, full bool, expires time.Time) {
	card, ok, valid := x1cMediaCard(frame)
	if !valid || (!ok && !full) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.observeCardLocked(card, ok, expires)
}

// observeReport updates card and state under one lock, so upload readiness never observes a mixed telemetry frame.
func (m *x1cMedia) observeReport(frame []byte, full bool, expires time.Time, state []byte) {
	card, ok, valid := x1cMediaCard(frame)
	m.mu.Lock()
	defer m.mu.Unlock()
	if valid && (ok || full) {
		m.observeCardLocked(card, ok, expires)
	} else if full && !valid {
		m.observeCardLocked(nil, false, expires)
	}
	var next string
	if json.Unmarshal(state, &next) == nil {
		// Entering or leaving STOPPED means a job ended or its evidence was revoked, so no earlier approval carries over.
		if !x1cUploadState(next) || (next != m.state && (next == x1cStoppedState || m.state == x1cStoppedState)) {
			m.signalUnsafeLocked()
		}
		m.state = next
	}
}

// x1cUploadState is the set of device states in which the card may be written. STOPPED is published only for a
// positively verified clean FAILED.
func x1cUploadState(state string) bool {
	return state == "IDLE" || state == "FINISHED" || state == x1cStoppedState
}

// stopped reports whether uploads currently rest on the STOPPED projection.
func (m *x1cMedia) stopped() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state == x1cStoppedState
}

func x1cMediaCard(frame []byte) (json.RawMessage, bool, bool) {
	var envelope struct {
		Print json.RawMessage `json:"print"`
	}
	if json.Unmarshal(frame, &envelope) != nil || len(envelope.Print) == 0 {
		return nil, false, false
	}
	var report map[string]json.RawMessage
	if json.Unmarshal(envelope.Print, &report) != nil {
		return nil, false, false
	}
	card, ok := report["sdcard"]
	return card, ok, true
}

func (m *x1cMedia) observeCardLocked(card json.RawMessage, ok bool, expires time.Time) {
	if !ok || (string(card) != "true" && string(card) != "false") {
		m.presentUntil, m.absentUntil = time.Time{}, time.Time{}
		m.signalUnsafeLocked()
		return
	}
	if string(card) == "false" {
		m.presentUntil = time.Time{}
		if m.absentUntil.IsZero() {
			if m.removed == nil {
				m.removed = make(chan struct{})
			}
			close(m.removed)
			m.removed = make(chan struct{})
		}
		m.absentUntil = expires
		m.signalUnsafeLocked()
		return
	}
	// A new positive after a gap cannot revive an upload started under the previous report.
	if !m.presentUntil.IsZero() && !m.presentUntil.After(time.Now()) {
		m.signalUnsafeLocked()
	}
	m.absentUntil = time.Time{}
	m.presentUntil = expires
}

func (m *x1cMedia) signalUnsafeLocked() {
	if m.unsafe != nil {
		close(m.unsafe)
		m.unsafe = nil
	}
}

func (m *x1cMedia) invalidate() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.signalUnsafeLocked()
	m.mu.Unlock()
}

func (m *x1cMedia) refreshNeeded() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return x1cUploadState(m.state) && m.absentUntil.IsZero() &&
		!m.presentUntil.IsZero() && !m.presentUntil.After(time.Now())
}

func (m *x1cMedia) uploadReady() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	return x1cUploadState(m.state) && m.absentUntil.IsZero() && m.presentUntil.After(now)
}

func (m *x1cMedia) snapshot() (removed <-chan struct{}, absentUntil, presentUntil time.Time) {
	if m == nil {
		return nil, time.Time{}, time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removed, m.absentUntil, m.presentUntil
}

func (m *x1cMedia) unsafeSignal() <-chan struct{} {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unsafe == nil {
		m.unsafe = make(chan struct{})
	}
	return m.unsafe
}

// x1cStorage is the Filesystem of one X1C session. Files remain individually read-only; an eligible upload opt-in makes
// only the storage mount and directory writable.
type x1cStorage struct {
	done    <-chan struct{}
	enabled bool
	media   *x1cMedia
	open    func(context.Context) (x1cReader, error)
	slot    chan struct{}

	// Uploads are an independent opt-in from read-only browsing.
	uploadOptIn   bool
	scope         context.Context
	refreshUpload func(context.Context) error
	refreshMu     sync.Mutex
	refreshedAt   time.Time
}

var _ connectorapi.Filesystem = (*x1cStorage)(nil)

// newX1CStorage serves root read-only. Closing done cancels running operations and refuses later ones. The context
// passed to open ends with the operation the reader serves.
func newX1CStorage(done <-chan struct{}, root string, open func(context.Context) (x1cReader, error)) *x1cStorage {
	// A different root would need separate verification and a new access policy.
	return &x1cStorage{done: done, enabled: root == "/", open: open, slot: make(chan struct{}, 1)}
}

// uploadReady is the final gate for an X1C write. A positive sdcard report must still be fresh; omitted deltas do not
// renew it. The transaction rechecks this method before each stage as well.
func (s *x1cStorage) uploadReady() bool {
	if s == nil || !s.enabled || !s.uploadOptIn || s.media == nil || !s.media.uploadReady() {
		return false
	}
	if s.scope != nil && s.scope.Err() != nil {
		return false
	}
	select {
	case <-s.done:
		return false
	default:
	}
	return true
}

func (s *x1cStorage) uploadRefreshNeeded() bool {
	return s != nil && s.uploadOptIn && s.media != nil && (s.scope == nil || s.scope.Err() == nil) && s.media.refreshNeeded()
}

func (s *x1cStorage) refreshUploadIfNeeded(ctx context.Context) error {
	if !s.uploadRefreshNeeded() || s.refreshUpload == nil {
		return nil
	}
	s.refreshMu.Lock()
	if time.Since(s.refreshedAt) < time.Second {
		s.refreshMu.Unlock()
		return nil
	}
	s.refreshedAt = time.Now()
	s.refreshMu.Unlock()
	return s.refreshUpload(ctx)
}

// uploadInvalidated is the current media/state generation. The media mutex rotates it synchronously on every unsafe
// report or state transition, so a transaction waiting on this channel cannot miss an invalidation.
func (s *x1cStorage) uploadInvalidated() <-chan struct{} {
	if s == nil || s.media == nil {
		return nil
	}
	return s.media.unsafeSignal()
}

// Storages probes the verified root. It reports none without error only when disabled or the card is confirmed absent.
func (s *x1cStorage) Storages(ctx context.Context) ([]connectorapi.Storage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	none := []connectorapi.Storage{}
	if !s.enabled {
		return none, nil
	}
	if err := s.refreshUploadIfNeeded(ctx); err != nil {
		return nil, err
	}
	err := s.operate(ctx, func(r x1cReader, _ func() error) error {
		_, err := x1cListRoot(r)
		return err
	})
	if errors.Is(err, errX1CMediaAbsent) {
		return none, nil
	}
	if err != nil {
		return nil, err
	}
	return []connectorapi.Storage{{
		Mountpoint: "/" + storageName, Name: storageName, Type: "Bambu local storage", ReadOnly: !s.uploadReady(),
	}}, nil
}

// List returns a directory, or one file with the preview of its sole plate. Only a listing of a single .gcode.3mf file
// retrieves anything.
func (s *x1cStorage) List(ctx context.Context, p string) (connectorapi.Listing, error) {
	var none connectorapi.Listing
	if err := ctx.Err(); err != nil {
		return none, err
	}
	if p == "" {
		storages, err := s.Storages(ctx)
		if err != nil {
			return none, err
		}
		listing := connectorapi.Listing{Directory: connectorapi.File{Folder: true, ReadOnly: true}}
		if len(storages) > 0 {
			listing.Entries = []connectorapi.File{{Path: storageName, Name: storageName, Folder: true, ReadOnly: !s.uploadReady()}}
		}
		return listing, nil
	}
	remote, err := storagePath(p, true)
	if err != nil {
		return none, err
	}
	if x1cGlob(remote) {
		return none, connectorapi.PathNotAllowed.New("path contains a wildcard")
	}
	if !s.enabled {
		return none, connectorapi.ErrNoFilesystem
	}
	name := strings.TrimPrefix(remote, "/")
	if name != "" && !x1cSliceName(name) {
		return none, x1cRefused("only root slice files are exposed")
	}
	var listing connectorapi.Listing
	err = s.operate(ctx, func(r x1cReader, interrupted func() error) error {
		listing, err = x1cList(r, p, name, interrupted)
		if err == nil && name == "" {
			listing.Directory.ReadOnly = !s.uploadReady()
		}
		return err
	})
	if errors.Is(err, errX1CMediaAbsent) {
		return none, x1cNothingAtPath()
	}
	if err != nil {
		return none, err
	}
	return listing, nil
}

// operate runs fn with a fresh reader: one operation at a time, cancelled on disconnect or card removal. The deadline
// includes the wait for the printer's single slot.
func (s *x1cStorage) operate(caller context.Context, fn func(x1cReader, func() error) error) error {
	ctx, cancel := context.WithTimeout(caller, ftps.X1COperationTimeout)
	defer cancel()
	removed, _, _ := s.media.snapshot()
	// interrupted is why the operation must not answer, if it must not.
	interrupted := func() error {
		if err := caller.Err(); err != nil {
			return err
		}
		select {
		case <-s.done:
			return fault.PrinterSessionEnded.New("printer disconnected")
		default:
		}
		current, absentUntil, _ := s.media.snapshot()
		if !absentUntil.IsZero() {
			if time.Now().Before(absentUntil) {
				return errX1CMediaAbsent
			}
			return x1cRefused("printer card status is stale")
		}
		if current != removed {
			return x1cRefused("card changed during storage operation")
		}
		if ctx.Err() != nil {
			return x1cRefused("printer storage operation timed out")
		}
		return nil
	}
	if err := interrupted(); err != nil {
		return err
	}
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-removed:
			cancel()
		case <-ctx.Done():
		}
	}()
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
	}
	if err := interrupted(); err != nil {
		return err
	}
	reader, err := s.open(ctx)
	if err != nil {
		if stopped := interrupted(); stopped != nil {
			return stopped
		}
		return x1cReaderError(err)
	}
	closeReader := sync.OnceFunc(func() { _ = reader.Close() })
	stop := context.AfterFunc(ctx, closeReader)
	if err = interrupted(); err == nil {
		err = fn(reader, interrupted)
	}
	stop()
	closeReader()
	if stopped := interrupted(); stopped != nil {
		return stopped
	}
	return err
}

// x1cSliceName requires one safe, non-hidden filename. In particular, a slash anywhere rules out the whole name.
func x1cSliceName(name string) bool {
	return ftps.ValidX1CSegment(name) && !strings.HasPrefix(name, ".") &&
		strings.HasSuffix(strings.ToLower(name), ".gcode.3mf")
}

// x1cSliceEntry checks uniqueness against the unfiltered listing. Even a directory or link with a case-equivalent
// name makes a regular file ambiguous. The caller checks for a missing exact match separately.
func x1cSliceEntry(e ftps.UnixEntry, matches int) bool {
	return matches == 1 && !e.Folder() && !e.Special() && x1cSliceName(e.Name)
}

// x1cList checks a fresh root listing even for a direct file request.
func x1cList(r x1cReader, p, name string, interrupted func() error) (connectorapi.Listing, error) {
	var none connectorapi.Listing
	entries, err := x1cListRoot(r)
	if err != nil {
		return none, err
	}
	if name != "" {
		entry, matches := ftps.LookupUnixEntry(entries, name)
		if matches == 0 {
			return none, x1cNothingAtPath()
		}
		if !x1cSliceEntry(entry, matches) {
			return none, x1cRefused("not an unambiguous regular slice file")
		}
		if err := interrupted(); err != nil {
			return none, err
		}
		return x1cFileListing(r, p, entry)
	}
	listing := connectorapi.Listing{Directory: connectorapi.File{Path: p, Name: storageName, Folder: true, ReadOnly: true}}
	for _, e := range entries {
		if x1cSliceEntry(ftps.LookupUnixEntry(entries, e.Name)) {
			listing.Entries = append(listing.Entries, x1cFile(p+"/"+e.Name, e))
		}
	}
	if !x1cReplyFits(listing) {
		return none, x1cRefused("directory listing is too large")
	}
	return listing, nil
}

// x1cFileListing describes one file. A missing, invalid, ambiguous or oversized picture leaves the preview empty, but a
// failed or inconsistent retrieval is an error so the host does not remember the file as having no picture.
func x1cFileListing(r x1cReader, p string, entry ftps.UnixEntry) (connectorapi.Listing, error) {
	listing := connectorapi.Listing{Directory: x1cFile(p, entry)}
	if entry.Size == 0 || entry.Size > x1cpreview.MaxArchiveBytes {
		return listing, nil
	}
	archive, err := r.Retrieve("/"+entry.Name, entry.Size+1)
	if err != nil {
		return connectorapi.Listing{}, x1cReaderError(err)
	}
	if int64(len(archive)) != entry.Size {
		return connectorapi.Listing{}, x1cRefused("file size changed while it was being read")
	}
	listing.Directory.Preview = x1cpreview.PNG(archive, 0)
	if !x1cReplyFits(listing) {
		listing.Directory.Preview = nil
	}
	return listing, nil
}

func x1cReplyFits(listing connectorapi.Listing) bool {
	data, err := json.Marshal(listing)
	return err == nil && len(data) <= x1cMaxReplyBytes
}

// x1cReaderError drops the reader's own text, which may describe credentials or the connection.
func x1cReaderError(err error) error {
	if errors.Is(err, errX1CMediaAbsent) {
		return errX1CMediaAbsent
	}
	return x1cRefused("printer storage is unavailable")
}

// x1cRefused reports a path the driver could not or would not read. X1C storage raises only faults the SDK registers:
// the host does not know this module's codes and reports them as an undocumented server error.
func x1cRefused(detail string) *fault.Fault {
	return connectorapi.ListingRefused.New(detail).Wrap(connectorapi.ErrListingRefused)
}

func x1cNothingAtPath() error {
	return connectorapi.ListingRefused.New("path not found on printer").
		Wrap(errors.Join(connectorapi.ErrListingRefused, connectorapi.ErrNothingAtPath))
}

// x1cGlob reports wildcard characters anywhere in a path.
func x1cGlob(p string) bool { return strings.ContainsAny(p, ftps.X1CGlobChars) }

func x1cFile(p string, e ftps.UnixEntry) connectorapi.File {
	return connectorapi.File{
		Path: p, Name: e.Name, Size: e.Size, Modified: x1cModified(e, time.Now()), ReadOnly: true,
	}
}

func x1cListRoot(r x1cReader) ([]ftps.UnixEntry, error) {
	return x1cListRootLimit(r, x1cMaxListingBytes)
}

func x1cListRootLimit(r x1cReader, limit int64) ([]ftps.UnixEntry, error) {
	data, err := r.List("/", limit+1)
	// A reader either cuts a longer listing or refuses it.
	if errors.Is(err, ftps.ErrX1CLimit) || (err == nil && int64(len(data)) > limit) {
		return nil, x1cRefused("directory listing is too large")
	}
	if err != nil {
		return nil, x1cReaderError(err)
	}
	entries, err := ftps.ParseUnixListing(data, x1cMaxEntries)
	if errors.Is(err, ftps.ErrUnixListingLimit) {
		return nil, x1cRefused("directory has too many entries")
	}
	if err != nil {
		return nil, x1cRefused("printer sent a malformed directory listing")
	}
	return entries, nil
}

// x1cModified converts a LIST date, read as UTC, to Unix seconds, or zero if unreadable. LIST replaces the year with a
// time of day for recent files, which then are the latest such date that is not more than a day ahead of now.
func x1cModified(e ftps.UnixEntry, now time.Time) int64 {
	if !strings.Contains(e.YearOrClock, ":") {
		t, err := time.Parse("Jan 2 2006", e.Month+" "+e.Day+" "+e.YearOrClock)
		if err != nil {
			return 0
		}
		return t.Unix()
	}
	for _, year := range []int{now.UTC().Year() + 1, now.UTC().Year(), now.UTC().Year() - 1} {
		t, err := time.Parse("Jan 2 15:04 2006", fmt.Sprintf("%s %s %s %d", e.Month, e.Day, e.YearOrClock, year))
		if err == nil && !t.After(now.Add(24*time.Hour)) {
			return t.Unix()
		}
	}
	return 0
}
