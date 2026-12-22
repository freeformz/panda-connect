package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/skaronator/panda-connect/internal/ftps"
	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

const (
	x1cMaxDepth        = 8 // Path segments below the mount.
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

// errX1CMediaAbsent is what an x1cReader, or the function opening one, wraps when the printer itself confirmed that no
// card is inserted. Every other error means storage is unavailable, so a failed login, a refused command or a broken
// connection is never mistaken for a missing card.
var errX1CMediaAbsent = errors.New("x1c storage media is absent")

// x1cStorage is the read-only Filesystem of one X1C session. It holds no listing or preview cache.
type x1cStorage struct {
	done <-chan struct{}
	// root is the verified printer directory exposed as the sdcard mount. No firmware has one yet: empty or unsafe
	// roots expose nothing and never open a reader.
	root []string
	// enabled is separate from root because the printer's top directory has no segments.
	enabled bool
	open    func(context.Context) (x1cReader, error)
	slot    chan struct{}
}

var _ connectorapi.Filesystem = (*x1cStorage)(nil)

// newX1CStorage serves root read-only. Closing done cancels running operations and refuses later ones. The context
// passed to open ends with the operation the reader serves.
func newX1CStorage(done <-chan struct{}, root string, open func(context.Context) (x1cReader, error)) *x1cStorage {
	s := &x1cStorage{done: done, open: open, slot: make(chan struct{}, 1)}
	if root == "/" {
		s.enabled = true
		return s
	}
	rest, absolute := strings.CutPrefix(root, "/")
	segments := strings.Split(rest, "/")
	if absolute && !slices.ContainsFunc(segments, x1cUnsafeSegment) {
		s.root, s.enabled = segments, true
	}
	return s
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
	err := s.operate(ctx, func(r x1cReader) error {
		dir, err := s.mountDirectory(r)
		if err == nil {
			_, err = x1cListDirectory(r, dir)
		}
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
	var segments []string
	if remote != "/" {
		segments = strings.Split(remote[1:], "/")
		if slices.ContainsFunc(segments, x1cUnsafeSegment) {
			return none, connectorapi.PathNotAllowed.New("path contains a wildcard")
		}
	}
	if !s.enabled {
		return none, connectorapi.ErrNoFilesystem
	}
	if len(segments) > x1cMaxDepth {
		return none, x1cRefused("path is too deep")
	}
	var listing connectorapi.Listing
	err = s.operate(ctx, func(r x1cReader) error {
		listing, err = s.list(r, p, segments)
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

// operate runs fn with a fresh reader: one operation at a time, cancelled on disconnect. The deadline includes the wait
// for the printer's single slot.
func (s *x1cStorage) operate(caller context.Context, fn func(x1cReader) error) error {
	ctx, cancel := context.WithTimeout(caller, ftps.X1COperationTimeout)
	defer cancel()
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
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
		if ctx.Err() != nil {
			return x1cRefused("printer storage operation timed out")
		}
		return nil
	}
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
	defer func() { stop(); closeReader() }()
	err = fn(reader)
	if stopped := interrupted(); stopped != nil {
		return stopped
	}
	return err
}

// mountDirectory verifies every ancestor of the root and returns its printer path.
func (s *x1cStorage) mountDirectory(r x1cReader) (string, error) {
	dir := "/"
	for _, segment := range s.root {
		entries, err := x1cListDirectory(r, dir)
		if err != nil {
			return "", err
		}
		entry, matches := ftps.LookupUnixEntry(entries, segment)
		if matches != 1 || !entry.Folder() {
			return "", x1cRefused("verified storage root is unavailable")
		}
		dir = path.Join(dir, segment)
	}
	return dir, nil
}

// list finds each segment in an exact listing of its parent before using it.
func (s *x1cStorage) list(r x1cReader, p string, segments []string) (connectorapi.Listing, error) {
	var none connectorapi.Listing
	dir, err := s.mountDirectory(r)
	if err != nil {
		return none, err
	}
	directory := connectorapi.File{Path: p, Name: path.Base(p), Folder: true, ReadOnly: true}
	for i, segment := range segments {
		entries, err := x1cListDirectory(r, dir)
		if err != nil {
			return none, err
		}
		entry, matches := ftps.LookupUnixEntry(entries, segment)
		switch {
		case matches == 0:
			return none, x1cNothingAtPath()
		case matches > 1:
			return none, x1cRefused("name is ambiguous on the printer")
		case entry.Special():
			return none, x1cRefused("links and special files are not exposed")
		}
		remote := path.Join(dir, segment)
		if !entry.Folder() {
			if i != len(segments)-1 {
				return none, x1cNothingAtPath()
			}
			return x1cFileListing(r, p, remote, entry)
		}
		dir, directory.Modified = remote, x1cModified(entry, time.Now())
	}
	entries, err := x1cListDirectory(r, dir)
	if err != nil {
		return none, err
	}
	listing := connectorapi.Listing{Directory: directory}
	for _, e := range entries {
		child := p + "/" + e.Name
		// Anything a later request would refuse is not shown.
		if _, matches := ftps.LookupUnixEntry(entries, e.Name); matches != 1 || e.Special() || x1cUnsafeSegment(e.Name) {
			continue
		}
		if _, err := storagePath(child, true); err != nil || len(segments) >= x1cMaxDepth {
			continue
		}
		listing.Entries = append(listing.Entries, x1cFile(child, e))
	}
	if !x1cReplyFits(listing) {
		return none, x1cRefused("directory listing is too large")
	}
	return listing, nil
}

// x1cFileListing describes one file. A missing, invalid, ambiguous or oversized picture leaves the preview empty, but a
// failed or inconsistent retrieval is an error so the host does not remember the file as having no picture.
func x1cFileListing(r x1cReader, p, remote string, entry ftps.UnixEntry) (connectorapi.Listing, error) {
	listing := connectorapi.Listing{Directory: x1cFile(p, entry)}
	slice := strings.HasSuffix(strings.ToLower(entry.Name), ".gcode.3mf")
	if !slice || entry.Size == 0 || entry.Size > x1cpreview.MaxArchiveBytes {
		return listing, nil
	}
	archive, err := r.Retrieve(remote, entry.Size+1)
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

func x1cUnsafeSegment(segment string) bool { return !ftps.ValidX1CSegment(segment) }

// x1cGlob reports wildcard characters anywhere in a path.
func x1cGlob(p string) bool { return strings.ContainsAny(p, ftps.X1CGlobChars) }

func x1cFile(p string, e ftps.UnixEntry) connectorapi.File {
	size := e.Size
	if e.Folder() {
		size = 0
	}
	return connectorapi.File{
		Path: p, Name: e.Name, Folder: e.Folder(), Size: size, Modified: x1cModified(e, time.Now()), ReadOnly: true,
	}
}

func x1cListDirectory(r x1cReader, dir string) ([]ftps.UnixEntry, error) {
	data, err := r.List(dir, x1cMaxListingBytes+1)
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
