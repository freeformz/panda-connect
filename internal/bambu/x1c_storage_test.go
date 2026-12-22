package bambu

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/skaronator/panda-connect/internal/ftps"
	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

// fakeX1CReader is a synthetic card. It records every command as "LIST path", "RETR path", "OPEN" or "CLOSE".
type fakeX1CReader struct {
	mu                            sync.Mutex
	listings                      map[string]string
	files                         map[string][]byte
	commands                      []string
	openErr, listErr, retrieveErr error
	entered, closed               chan struct{}
	ignoreLimit, blockList        bool
}

func (f *fakeX1CReader) record(command string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, command)
}

func (f *fakeX1CReader) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.commands)
}

func (f *fakeX1CReader) open(context.Context) (x1cReader, error) {
	f.record("OPEN")
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = make(chan struct{})
	return &fakeX1CConnection{card: f, closed: f.closed}, nil
}

type fakeX1CConnection struct {
	card   *fakeX1CReader
	closed chan struct{}
	once   sync.Once
}

func (c *fakeX1CConnection) List(p string, limit int64) ([]byte, error) {
	c.card.record("LIST " + p)
	if c.card.blockList {
		c.card.entered <- struct{}{}
		<-c.closed
		return nil, errors.New("closed")
	}
	if c.card.listErr != nil {
		return nil, c.card.listErr
	}
	listing, ok := c.card.listings[p]
	if !ok {
		return nil, errors.New("550 no such directory")
	}
	return []byte(listing)[:min(int64(len(listing)), limit)], nil
}

func (c *fakeX1CConnection) Retrieve(p string, limit int64) ([]byte, error) {
	c.card.record("RETR " + p)
	if c.card.retrieveErr != nil {
		return nil, c.card.retrieveErr
	}
	data := c.card.files[p]
	if c.card.ignoreLimit {
		return data, nil
	}
	return data[:min(int64(len(data)), limit)], nil
}

func (c *fakeX1CConnection) Close() error {
	c.once.Do(func() {
		c.card.record("CLOSE")
		close(c.closed)
	})
	return nil
}

func x1cLine(kind string, size int, name string) string {
	return fmt.Sprintf("%srwxr-xr-x 1 ftp ftp %d Jan 05 2025 %s\r\n", kind, size, name)
}

func x1cPNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func x1cArchive(t *testing.T, members map[string][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, content := range members {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// x1cCard mounts /cache holding one single-plate slice.
func x1cCard(t *testing.T) (*fakeX1CReader, []byte) {
	t.Helper()
	picture := x1cPNG(t)
	archive := x1cArchive(t, map[string][]byte{"Metadata/plate_1.png": picture})
	return &fakeX1CReader{
		listings: map[string]string{
			"/":             x1cLine("d", 4096, "cache") + x1cLine("d", 4096, "private"),
			"/cache":        x1cLine("-", len(archive), "single plate.gcode.3mf") + x1cLine("d", 4096, "nested"),
			"/cache/nested": "",
		},
		files: map[string][]byte{"/cache/single plate.gcode.3mf": archive},
	}, picture
}

func assertX1CNoRetrieve(t *testing.T, f *fakeX1CReader) {
	t.Helper()
	for _, command := range f.recorded() {
		if strings.HasPrefix(command, "RETR") {
			t.Fatalf("retrieved: %v", f.recorded())
		}
	}
}

func TestX1CStorageBrowse(t *testing.T) {
	f, _ := x1cCard(t)
	s := newX1CStorage(nil, "/cache", f.open)

	storages, err := s.Storages(t.Context())
	want := []connectorapi.Storage{{Mountpoint: "/sdcard", Name: "sdcard", Type: "Bambu local storage", ReadOnly: true}}
	if err != nil || !slices.Equal(storages, want) {
		t.Fatalf("storages: %+v %v", storages, err)
	}
	if got := f.recorded(); !slices.Equal(got, []string{"OPEN", "LIST /", "LIST /cache", "CLOSE"}) {
		t.Fatalf("discovery commands: %v", got)
	}
	root, err := s.List(t.Context(), "")
	if err != nil || !root.Directory.Folder || len(root.Entries) != 1 ||
		root.Entries[0].Path != "sdcard" || !root.Entries[0].ReadOnly {
		t.Fatalf("root: %+v %v", root, err)
	}
	listing, err := s.List(t.Context(), "sdcard")
	if err != nil || len(listing.Entries) != 2 || !listing.Directory.ReadOnly {
		t.Fatalf("mount: %+v %v", listing, err)
	}
	modified := time.Date(2025, 1, 5, 0, 0, 0, 0, time.UTC).Unix()
	file, folder := listing.Entries[0], listing.Entries[1]
	if file.Path != "sdcard/single plate.gcode.3mf" || file.Size != int64(len(f.files["/cache/single plate.gcode.3mf"])) ||
		file.Modified != modified || !file.ReadOnly || file.Preview != nil {
		t.Fatalf("file entry: %+v", file)
	}
	if !folder.Folder || folder.Size != 0 || folder.Path != "sdcard/nested" {
		t.Fatalf("folder entry: %+v", folder)
	}
	nested, err := s.List(t.Context(), "sdcard/nested")
	if err != nil || !nested.Directory.Folder || nested.Directory.Modified != modified || len(nested.Entries) != 0 {
		t.Fatalf("nested: %+v %v", nested, err)
	}
	assertX1CNoRetrieve(t, f)
}

func TestX1CStorageTopDirectoryRoot(t *testing.T) {
	f, _ := x1cCard(t)
	listing, err := newX1CStorage(nil, "/", f.open).List(t.Context(), "sdcard")
	if err != nil || len(listing.Entries) != 2 {
		t.Fatalf("listing: %+v %v", listing, err)
	}
}

func TestX1CStorageSolePlatePreview(t *testing.T) {
	f, picture := x1cCard(t)
	s := newX1CStorage(nil, "/cache", f.open)
	listing, err := s.List(t.Context(), "sdcard/single plate.gcode.3mf")
	if err != nil {
		t.Fatal(err)
	}
	file := listing.Directory
	if !bytes.Equal(file.Preview, picture) || file.Folder || !file.ReadOnly || file.Modified == 0 ||
		file.Path != "sdcard/single plate.gcode.3mf" || file.Name != "single plate.gcode.3mf" || len(listing.Entries) != 0 {
		t.Fatalf("file: %+v", file)
	}
	// A replaced file is read again; nothing is cached.
	replaced := x1cArchive(t, map[string][]byte{"Metadata/plate_1.png": picture, "Metadata/plate_2.png": picture})
	f.files["/cache/single plate.gcode.3mf"] = replaced
	f.listings["/cache"] = x1cLine("-", len(replaced), "single plate.gcode.3mf")
	listing, err = s.List(t.Context(), "sdcard/single plate.gcode.3mf")
	if err != nil || listing.Directory.Preview != nil || listing.Directory.Size != int64(len(replaced)) {
		t.Fatalf("multi-plate file: %+v %v", listing, err)
	}
}

func TestX1CStorageNoPreview(t *testing.T) {
	for _, test := range []struct {
		name, file string
		size       int
		content    []byte
		retrieved  bool
	}{
		{"not a slice", "model.3mf", 4, []byte("data"), false},
		{"empty", "empty.gcode.3mf", 0, nil, false},
		{"oversized archive", "huge.gcode.3mf", int(x1cpreview.MaxArchiveBytes) + 1, []byte("data"), false},
		{"not a ZIP", "broken.gcode.3mf", 4, []byte("data"), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _ := x1cCard(t)
			f.listings["/cache"] = x1cLine("-", test.size, test.file)
			f.files["/cache/"+test.file] = test.content
			listing, err := newX1CStorage(nil, "/cache", f.open).List(t.Context(), "sdcard/"+test.file)
			if err != nil || listing.Directory.Preview != nil || listing.Directory.Size != int64(test.size) {
				t.Fatalf("listing: %+v %v", listing, err)
			}
			if got := slices.Contains(f.recorded(), "RETR /cache/"+test.file); got != test.retrieved {
				t.Fatalf("commands: %v", f.recorded())
			}
		})
	}
}

func TestX1CStorageRetrievalFailures(t *testing.T) {
	for _, mode := range []string{"error", "short", "long", "unbounded"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := x1cCard(t)
			name := "/cache/single plate.gcode.3mf"
			switch mode {
			case "error":
				f.retrieveErr = errors.New("secret-code")
			case "short":
				f.files[name] = f.files[name][1:]
			case "long":
				f.files[name] = append(f.files[name], 0)
			case "unbounded":
				f.ignoreLimit = true
				f.files[name] = make([]byte, int(x1cpreview.MaxArchiveBytes)+1)
			}
			listing, err := newX1CStorage(nil, "/cache", f.open).List(t.Context(), "sdcard/single plate.gcode.3mf")
			leaked := err != nil && strings.Contains(err.Error(), "secret-code")
			if !fault.HasCode(err, connectorapi.ListingRefused.Code()) || leaked || listing.Directory.Path != "" {
				t.Fatalf("listing: %+v %v", listing, err)
			}
		})
	}
}

func TestX1CStorageMediaAbsentAndUnavailable(t *testing.T) {
	absent := fmt.Errorf("550: %w", errX1CMediaAbsent)
	for _, test := range []struct {
		name                          string
		openErr, listErr, retrieveErr error
	}{
		{name: "open", openErr: absent},
		{name: "list", listErr: absent},
		{name: "retrieve", retrieveErr: absent},
	} {
		t.Run("absent at "+test.name, func(t *testing.T) {
			f, _ := x1cCard(t)
			f.openErr, f.listErr, f.retrieveErr = test.openErr, test.listErr, test.retrieveErr
			s := newX1CStorage(nil, "/cache", f.open)
			_, err := s.List(t.Context(), "sdcard/single plate.gcode.3mf")
			if !errors.Is(err, connectorapi.ErrNothingAtPath) || !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
				t.Fatalf("list: %v", err)
			}
			if test.name == "retrieve" {
				return
			}
			if storages, err := s.Storages(t.Context()); err != nil || storages == nil || len(storages) != 0 {
				t.Fatalf("storages: %+v %v", storages, err)
			}
			if root, err := s.List(t.Context(), ""); err != nil || len(root.Entries) != 0 {
				t.Fatalf("root: %+v %v", root, err)
			}
		})
	}
	for _, test := range []struct {
		name             string
		openErr, listErr error
	}{
		{name: "failed login", openErr: errors.New("530 secret-code")},
		{name: "failed listing", listErr: errors.New("secret-code")},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _ := x1cCard(t)
			f.openErr, f.listErr = test.openErr, test.listErr
			s := newX1CStorage(nil, "/cache", f.open)
			storages, err := s.Storages(t.Context())
			if !fault.HasCode(err, connectorapi.ListingRefused.Code()) || errors.Is(err, connectorapi.ErrNothingAtPath) ||
				storages != nil || strings.Contains(err.Error(), "secret-code") {
				t.Fatalf("storages: %+v %v", storages, err)
			}
			if _, err := s.List(t.Context(), ""); !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
				t.Fatalf("root: %v", err)
			}
		})
	}
}

func TestX1CStorageDisabledNeverOpens(t *testing.T) {
	for _, root := range []string{"", "cache", "/cache/", "//cache", "/..", "/cache/../private", "/a*", "/a[1]"} {
		t.Run(root, func(t *testing.T) {
			f, _ := x1cCard(t)
			s := newX1CStorage(nil, root, f.open)
			if storages, err := s.Storages(t.Context()); err != nil || storages == nil || len(storages) != 0 {
				t.Fatalf("storages: %+v %v", storages, err)
			}
			if listing, err := s.List(t.Context(), ""); err != nil || len(listing.Entries) != 0 {
				t.Fatalf("root: %+v %v", listing, err)
			}
			if _, err := s.List(t.Context(), "sdcard"); !errors.Is(err, connectorapi.ErrNoFilesystem) {
				t.Fatalf("list: %v", err)
			}
			if len(f.recorded()) != 0 {
				t.Fatalf("commands: %v", f.recorded())
			}
		})
	}
}

func TestX1CStorageUnsafePathsNeverOpen(t *testing.T) {
	f, _ := x1cCard(t)
	s := newX1CStorage(nil, "/cache", f.open)
	for _, p := range []string{
		"/sdcard", "/sdcard/a", "sdcard/", "sdcard/..", "sdcard/../private", "sdcard/a/../../x", "sdcard//a", "sdcard/./a",
		"sdcard/a\r\nDELE /x", "sdcard/a\x00", "sdcard/a\x7f", "sdcard/a\\b", "sdcard/%2e%2e/a", "sdcard/a%2Fb", "sdcard/*",
		"sdcard/a?", "sdcard/[ab]/c", "sdcard/{a,b}/c",
		"sdcard/[ab].gcode.3mf", "sdcard/a/{b}", "sdcard/ a", "elsewhere/a", "sdcard/" + strings.Repeat("a/", 600),
	} {
		if _, err := s.List(t.Context(), p); !fault.HasCode(err, connectorapi.PathNotAllowed.Code()) {
			t.Errorf("%q: %v", p, err)
		}
	}
	deep := "sdcard" + strings.Repeat("/a", x1cMaxDepth+1)
	if _, err := s.List(t.Context(), deep); !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
		t.Errorf("deep path: %v", err)
	}
	if len(f.recorded()) != 0 {
		t.Fatalf("commands: %v", f.recorded())
	}
}

func TestX1CStorageRefusedEntries(t *testing.T) {
	f, _ := x1cCard(t)
	f.listings["/cache"] = "total 9\r\n" +
		x1cLine("l", 1, "link -> /private") + x1cLine("p", 0, "pipe") + x1cLine("s", 0, "socket") +
		x1cLine("-", 1, "Twin.gcode.3mf") + x1cLine("-", 1, "twin.gcode.3mf") + x1cLine("d", 1, "[dir]") +
		x1cLine("-", 1, "bad%name") + x1cLine("-", 1, "tab	name") + x1cLine("d", 1, "..") +
		x1cLine("-", 1, "[ok].txt") + x1cLine("-", 1, "plain")
	s := newX1CStorage(nil, "/cache", f.open)
	listing, err := s.List(t.Context(), "sdcard")
	var names []string
	for _, e := range listing.Entries {
		names = append(names, e.Name)
	}
	if err != nil || !slices.Equal(names, []string{"plain"}) {
		t.Fatalf("entries: %q %v", names, err)
	}
	for _, test := range []struct {
		path    string
		code    fault.Code
		nothing bool
	}{
		{"sdcard/missing", connectorapi.ListingRefused.Code(), true},
		{"sdcard/Plain", connectorapi.ListingRefused.Code(), true},
		{"sdcard/plain/below", connectorapi.ListingRefused.Code(), true},
		{"sdcard/link", connectorapi.ListingRefused.Code(), false},
		{"sdcard/link/below", connectorapi.ListingRefused.Code(), false},
		{"sdcard/pipe", connectorapi.ListingRefused.Code(), false},
		{"sdcard/twin.gcode.3mf", connectorapi.ListingRefused.Code(), false},
		{"sdcard/[dir]", connectorapi.PathNotAllowed.Code(), false},
		{"sdcard/[ok].txt", connectorapi.PathNotAllowed.Code(), false},
	} {
		_, err := s.List(t.Context(), test.path)
		if !fault.HasCode(err, test.code) || errors.Is(err, connectorapi.ErrNothingAtPath) != test.nothing {
			t.Errorf("%q: %v", test.path, err)
		}
	}
	assertX1CNoRetrieve(t, f)
	for _, command := range f.recorded() {
		if command != "OPEN" && command != "CLOSE" && command != "LIST /" && command != "LIST /cache" {
			t.Fatalf("listed past a refused entry: %v", f.recorded())
		}
	}
}

func TestX1CStorageRootMustBeAnExactDirectory(t *testing.T) {
	for name, top := range map[string]string{
		"missing":   x1cLine("d", 1, "private"),
		"link":      x1cLine("l", 1, "cache -> /private"),
		"file":      x1cLine("-", 1, "cache"),
		"ambiguous": x1cLine("d", 1, "cache") + x1cLine("d", 1, "CACHE"),
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := x1cCard(t)
			f.listings["/"] = top
			s := newX1CStorage(nil, "/cache", f.open)
			if storages, err := s.Storages(t.Context()); !fault.HasCode(err, connectorapi.ListingRefused.Code()) || storages != nil {
				t.Fatalf("storages: %+v %v", storages, err)
			}
			if _, err := s.List(t.Context(), "sdcard"); !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
				t.Fatalf("list: %v", err)
			}
			if slices.Contains(f.recorded(), "LIST /cache") {
				t.Fatalf("commands: %v", f.recorded())
			}
		})
	}
}

func TestX1CStorageListingBounds(t *testing.T) {
	var many, wide strings.Builder
	for i := range x1cMaxEntries + 1 {
		many.WriteString(x1cLine("-", 1, fmt.Sprint(i)))
	}
	for i := range x1cMaxEntries {
		wide.WriteString(x1cLine("-", 1, fmt.Sprintf("%04d%s", i, strings.Repeat("&", 150))))
	}
	for name, test := range map[string]struct {
		listing string
		code    fault.Code
	}{
		"entries":     {many.String(), connectorapi.ListingRefused.Code()},
		"bytes":       {strings.Repeat(x1cLine("-", 1, strings.Repeat("a", 200)), 1500), connectorapi.ListingRefused.Code()},
		"reply size":  {wide.String(), connectorapi.ListingRefused.Code()},
		"garbage":     {"not a listing\r\n", connectorapi.ListingRefused.Code()},
		"padded name": {x1cLine("-", 1, " a"), connectorapi.ListingRefused.Code()},
		"type":        {x1cLine("?", 1, "a"), connectorapi.ListingRefused.Code()},
		"size":        {x1cLine("-", -1, "a"), connectorapi.ListingRefused.Code()},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := x1cCard(t)
			f.listings["/cache"] = test.listing
			listing, err := newX1CStorage(nil, "/cache", f.open).List(t.Context(), "sdcard")
			if !fault.HasCode(err, test.code) || len(listing.Entries) != 0 {
				t.Fatalf("listing: %d entries, %v", len(listing.Entries), err)
			}
		})
	}
}

// The transport refuses a response over the limit instead of returning it cut short.
func TestX1CStorageTransportListingLimit(t *testing.T) {
	f, _ := x1cCard(t)
	f.listErr = &ftps.X1CError{Stage: ftps.X1CStageTransfer, Err: ftps.ErrX1CLimit}
	_, err := newX1CStorage(nil, "/cache", f.open).List(t.Context(), "sdcard")
	if !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
		t.Fatalf("list: %v", err)
	}
}

func TestX1CStorageCancellationDisconnectAndSingleSlot(t *testing.T) {
	for _, end := range []string{"cancel", "disconnect", "deadline"} {
		t.Run(end, func(t *testing.T) {
			f, _ := x1cCard(t)
			f.blockList, f.entered = true, make(chan struct{}, 1)
			done := make(chan struct{})
			s := newX1CStorage(done, "/cache", f.open)
			ctx, cancel := context.WithCancel(t.Context())
			if end == "deadline" {
				ctx, cancel = context.WithTimeout(t.Context(), 200*time.Millisecond)
			}
			defer cancel()
			result := make(chan error, 1)
			go func() { _, err := s.List(ctx, "sdcard"); result <- err }()
			<-f.entered
			// A second operation waits for the slot without reaching the printer, and can give up.
			waiting, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer stop()
			if _, err := s.Storages(waiting); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("waiting operation: %v", err)
			}
			if got := f.recorded(); !slices.Equal(got, []string{"OPEN", "LIST /"}) {
				t.Fatalf("concurrent commands: %v", got)
			}
			switch end {
			case "cancel":
				cancel()
			case "disconnect":
				close(done)
			}
			select {
			case err := <-result:
				want := map[string]func() bool{
					"cancel":     func() bool { return errors.Is(err, context.Canceled) },
					"deadline":   func() bool { return errors.Is(err, context.DeadlineExceeded) },
					"disconnect": func() bool { return fault.HasCode(err, fault.PrinterSessionEnded.Code()) },
				}
				if !want[end]() {
					t.Fatalf("result: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("operation leaked")
			}
			if got := f.recorded(); !slices.Equal(got, []string{"OPEN", "LIST /", "CLOSE"}) {
				t.Fatalf("commands: %v", got)
			}
		})
	}
}

func TestX1CStorageClosedSessionNeverOpens(t *testing.T) {
	f, _ := x1cCard(t)
	done := make(chan struct{})
	close(done)
	s := newX1CStorage(done, "/cache", f.open)
	if _, err := s.Storages(t.Context()); !fault.HasCode(err, fault.PrinterSessionEnded.Code()) {
		t.Fatalf("storages: %v", err)
	}
	if _, err := s.List(t.Context(), "sdcard"); !fault.HasCode(err, fault.PrinterSessionEnded.Code()) {
		t.Fatalf("list: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.List(ctx, "sdcard"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	if len(f.recorded()) != 0 {
		t.Fatalf("commands: %v", f.recorded())
	}
}

func TestX1CStorageModified(t *testing.T) {
	now := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		month, day, yearOrClock string
		want                    time.Time
	}{
		{"Jan", "5", "2024", time.Date(2024, 1, 5, 0, 0, 0, 0, time.UTC)},
		{"Feb", "28", "23:59", time.Date(2025, 2, 28, 23, 59, 0, 0, time.UTC)},
		{"Mar", "2", "08:00", time.Date(2025, 3, 2, 8, 0, 0, 0, time.UTC)},
		{"Nov", "17", "12:00", time.Date(2024, 11, 17, 12, 0, 0, 0, time.UTC)},
		{"Feb", "29", "12:00", time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC)},
	} {
		if got := x1cModified(ftps.UnixEntry{Month: test.month, Day: test.day, YearOrClock: test.yearOrClock}, now); got != test.want.Unix() {
			t.Errorf("%s %s %s: %v", test.month, test.day, test.yearOrClock, time.Unix(got, 0).UTC())
		}
	}
	newYear := time.Date(2025, 12, 31, 23, 0, 0, 0, time.UTC)
	if got := x1cModified(ftps.UnixEntry{Month: "Jan", Day: "1", YearOrClock: "00:30"}, newYear); got != time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC).Unix() {
		t.Errorf("printer clock ahead of the new year: %v", time.Unix(got, 0).UTC())
	}
	if got := x1cModified(ftps.UnixEntry{Month: "Xyz", Day: "1", YearOrClock: "2024"}, now); got != 0 {
		t.Errorf("unreadable date: %d", got)
	}
}
