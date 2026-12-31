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

// x1cReader is the whole printer surface X1C storage may use. Paths are absolute printer paths. List returns the Unix
// LIST records of one directory and Retrieve the bytes of one file. Both return at most limit bytes, cutting or
// refusing a longer source. Close must be safe to call while List or Retrieve is running and must unblock them.
type x1cReader interface {
	List(path string, limit int64) ([]byte, error)
	Retrieve(path string, limit int64) ([]byte, error)
	Close() error
}

// Only explicit confirmation from the printer means no card is inserted, never an FTPS error or empty LIST.
var errX1CMediaAbsent = errors.New("x1c storage media is absent")

// x1cMedia tracks the last negative report for this connection. True and unknown both require an FTPS probe.
// A stale negative can no longer confirm absence, but an empty LIST cannot establish that a card returned either.
// Closing removed invalidates pending and active reads even if a new card arrives before the readers wake up.
type x1cMedia struct {
	mu          sync.Mutex
	absentUntil time.Time
	removed     chan struct{}
}

// observe receives only accepted status reports. Omitted deltas neither clear nor refresh an earlier report.
func (m *x1cMedia) observe(frame []byte, full bool, expires time.Time) {
	// Match Standard's last print object (never merge duplicate objects), then require the exact field name.
	var envelope struct {
		Print json.RawMessage `json:"print"`
	}
	var report map[string]json.RawMessage
	if json.Unmarshal(frame, &envelope) != nil || json.Unmarshal(envelope.Print, &report) != nil {
		return
	}
	card, ok := report["sdcard"]
	if !full && !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if string(card) != "false" {
		m.absentUntil = time.Time{}
		return
	}
	if m.absentUntil.IsZero() {
		close(m.removed)
		m.removed = make(chan struct{})
	}
	m.absentUntil = expires
}

func (m *x1cMedia) snapshot() (removed <-chan struct{}, absentUntil time.Time) {
	if m == nil {
		return nil, time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removed, m.absentUntil
}

// x1cStorage is the read-only Filesystem of one X1C session. It holds no listing or preview cache.
type x1cStorage struct {
	done    <-chan struct{}
	enabled bool
	media   *x1cMedia
	open    func(context.Context) (x1cReader, error)
	slot    chan struct{}
}

var _ connectorapi.Filesystem = (*x1cStorage)(nil)

// newX1CStorage serves root read-only. Closing done cancels running operations and refuses later ones. The context
// passed to open ends with the operation the reader serves.
func newX1CStorage(done <-chan struct{}, root string, open func(context.Context) (x1cReader, error)) *x1cStorage {
	// A different root would need separate verification and a new access policy.
	return &x1cStorage{done: done, enabled: root == "/", open: open, slot: make(chan struct{}, 1)}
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
		Mountpoint: "/" + storageName, Name: storageName, Type: "Bambu local storage", ReadOnly: true,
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
			listing.Entries = []connectorapi.File{{Path: storageName, Name: storageName, Folder: true, ReadOnly: true}}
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
	removed, _ := s.media.snapshot()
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
		current, absentUntil := s.media.snapshot()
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
	data, err := r.List("/", x1cMaxListingBytes+1)
	// A reader either cuts a longer listing or refuses it.
	if errors.Is(err, ftps.ErrX1CLimit) || (err == nil && len(data) > x1cMaxListingBytes) {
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
