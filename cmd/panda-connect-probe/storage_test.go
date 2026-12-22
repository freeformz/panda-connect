package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skaronator/panda-connect/internal/ftps"
	"github.com/skaronator/panda-connect/internal/mqttwire"
)

const (
	storageTestSerial   = "X1C-SYNTH-STORAGE"
	storageTestCode     = "storage-access-code"
	storageTestFirmware = "01.12.01.00"
	storageTestSlice    = "/cache/Private Job.gcode.3mf"
)

// fakeStorage is a synthetic filesystem that records every transport call.
type fakeStorage struct {
	calls    []string
	listings map[string]string
	archive  []byte

	openErr, listErr, retrieveErr, closeErr error

	deadline time.Duration // time left on the opener's context
}

func (f *fakeStorage) open(ctx context.Context, addr, pin, accessCode string) (storageReader, error) {
	if deadline, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(deadline)
	}
	f.calls = append(f.calls, "open "+addr+" "+pin+" "+accessCode)
	if f.openErr != nil {
		return nil, f.openErr
	}
	return f, nil
}

func (f *fakeStorage) List(path string, limit int64) ([]byte, error) {
	f.calls = append(f.calls, fmt.Sprintf("list %s %d", path, limit))
	return []byte(f.listings[path]), f.listErr
}

func (f *fakeStorage) Retrieve(path string, limit int64) ([]byte, error) {
	f.calls = append(f.calls, fmt.Sprintf("retrieve %s %d", path, limit))
	return f.archive, f.retrieveErr
}

func (f *fakeStorage) Close() error {
	f.calls = append(f.calls, "close")
	return f.closeErr
}

func (f *fakeStorage) Diagnostics() ftps.X1CDiagnostics {
	return ftps.X1CDiagnostics{TLSVersion: tls.VersionTLS12, PassiveCommand: "EPSV", DataResumed: true}
}

func storageTestPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func storageTestJobReport(t *testing.T, content string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "Private report.json")
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

// storageTestArchive stores a 3x2 picture in each .png member.
func storageTestArchive(t *testing.T, names ...string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, name := range names {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		content := []byte("synthetic")
		if strings.HasSuffix(name, ".png") {
			content = storageTestPNG(t, 3, 2)
		}
		if _, err := entry.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func storageTestLine(mode string, size int, name string) string {
	return fmt.Sprintf("%s 1 owner group %d Jan 02 03:04 %s\r\n", mode, size, name)
}

func newFakeStorage(t *testing.T) *fakeStorage {
	t.Helper()
	archive := storageTestArchive(t, "Metadata/plate_1.png", "Metadata/plate_1_small.png", "Metadata/plate_1.gcode", "Auxiliaries/Private Picture.png")
	return &fakeStorage{
		archive: archive,
		listings: map[string]string{
			"/":      storageTestLine("drwxrwxrwx", 0, "cache") + storageTestLine("-rw-rw-rw-", 4, "Private Root File"),
			"/cache": "total 2\r\n" + storageTestLine("-rw-rw-rw-", len(archive), "Private Job.gcode.3mf") + storageTestLine("-rw-rw-rw-", 4, "Private Other.3mf"),
		},
	}
}

func startStorageProbePrinter(t *testing.T, state, gcodeFile string) *fakeProbePrinter {
	t.Helper()
	p := startFakeProbePrinter(t, storageTestSerial, storageTestCode)
	p.version = storageTestVersion("Bambu Lab X1-Carbon", storageTestSerial, storageTestFirmware)
	p.statusFrames = [][]byte{
		[]byte(fmt.Sprintf(`{"print":{"command":"push_status","gcode_state":%q,"gcode_file":%q,"bed_temper":25,"nozzle_temper":26,"subtask_name":"Private Job Name"}}`, state, gcodeFile)),
	}
	return p
}

func storageTestVersion(product, serial, firmware string) []byte {
	return []byte(fmt.Sprintf(`{"info":{"command":"get_version","module":[{"name":"ota","product_name":%q,"sn":%q,"sw_ver":%q}]}}`, product, serial, firmware))
}

func storageTestOptions(p *fakeProbePrinter, f *fakeStorage) storageProbeOptions {
	return storageProbeOptions{
		address:          p.address(),
		serial:           p.serial,
		codeFile:         p.codeFile,
		pin:              p.fingerprint,
		firmware:         storageTestFirmware,
		slice:            storageTestSlice,
		open:             f.open,
		handshakeTimeout: 2 * time.Second,
	}
}

func runStorageTest(t *testing.T, opts storageProbeOptions) (storageProbeReport, string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runStorageProbe(t.Context(), opts, &out)
	var report storageProbeReport
	if decodeErr := json.Unmarshal(out.Bytes(), &report); decodeErr != nil {
		t.Fatalf("decode report %q: %v (probe error: %v)", out.String(), decodeErr, err)
	}
	combined := out.String()
	if err != nil {
		combined += err.Error()
	}
	for _, private := range []string{storageTestSerial, storageTestCode, opts.pin, "Private", "cache", "127.0.0.1", "leaky"} {
		if strings.Contains(combined, private) {
			t.Fatalf("output contains private value %q: %s", private, combined)
		}
	}
	return report, out.String(), err
}

func TestStorageProbeReadsOnlyApprovedSlice(t *testing.T) {
	p := startStorageProbePrinter(t, "IDLE", "/data/Metadata/plate_1.gcode")
	f := newFakeStorage(t)
	opts := storageTestOptions(p, f)
	opts.pin = strings.ToUpper(p.fingerprint)
	report, _, err := runStorageTest(t, opts)
	if err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{
		"open 127.0.0.1:990 " + p.fingerprint + " " + storageTestCode,
		"list / 262145",
		"list /cache 262145",
		fmt.Sprintf("retrieve %s %d", storageTestSlice, len(f.archive)+1),
		"close",
	}
	if !slices.Equal(f.calls, wantCalls) {
		t.Fatalf("calls = %q, want %q", f.calls, wantCalls)
	}
	if got := p.recordedCommands(); !slices.Equal(got, []string{"info.get_version", "pushing.pushall"}) || len(p.unexpected()) != 0 {
		t.Fatalf("MQTT commands = %q, unexpected = %q", got, p.unexpected())
	}
	if report.Result != "ok" || report.Mode != "read-only-storage" || !report.IdentityVerified || report.Firmware != storageTestFirmware ||
		report.PrinterState != "IDLE" || report.ArchiveBytes != int64(len(f.archive)) ||
		report.ListingExample != "-rw-rw-rw- LINKS OWNER GROUP SIZE Mon DD HH:MM NAME" {
		t.Fatalf("unexpected report: %+v", report)
	}
	wantTransport := storageTransport{TLSVersion: "TLS 1.2", PassiveCommand: "EPSV", DataResumed: true}
	if report.Transport == nil || *report.Transport != wantTransport {
		t.Fatalf("transport = %+v", report.Transport)
	}
	if f.deadline <= 0 || f.deadline > ftps.X1COperationTimeout {
		t.Fatalf("storage deadline = %s", f.deadline)
	}
	wantListings := []storageListing{
		{Depth: 0, Bytes: len(f.listings["/"]), Files: 1, Directories: 1},
		{Depth: 1, Bytes: len(f.listings["/cache"]), Files: 2},
	}
	if !slices.Equal(report.Listings, wantListings) {
		t.Fatalf("listings = %+v", report.Listings)
	}
	size := len(storageTestPNG(t, 3, 2))
	wantPreviews := []storagePreview{
		{Name: "Metadata/plate_1.png", Bytes: uint64(size)}, {Name: "Metadata/plate_1_small.png", Bytes: uint64(size)},
	}
	if report.Archive == nil || report.Archive.Entries != 4 || report.Archive.OtherPNG != 1 || !slices.Equal(report.Archive.Previews, wantPreviews) {
		t.Fatalf("archive = %+v", report.Archive)
	}
	wantPreview := storagePreviewUse{Usable: true, Width: 3, Height: 2, Bytes: size}
	if report.Preview == nil || *report.Preview != wantPreview {
		t.Fatalf("preview = %+v", report.Preview)
	}
	job := report.IdleJob
	if job == nil || job.GCodeFileForm != "plate_gcode" || job.Plate != 1 || job.PlatePreview == nil || *job.PlatePreview != wantPreview {
		t.Fatalf("idle job = %+v", job)
	}
	if report.ApprovedJob != nil {
		t.Fatalf("approved job without a report: %+v", report.ApprovedJob)
	}
}

func TestStorageProbeApprovedJobReport(t *testing.T) {
	const jobReport = `{"print":{"command":"push_status","gcode_state":"RUNNING","gcode_file":"/data/Metadata/plate_1.gcode","subtask_name":"Private Name"}}`
	t.Run("compared separately from idle metadata", func(t *testing.T) {
		p := startStorageProbePrinter(t, "IDLE", "")
		opts := storageTestOptions(p, newFakeStorage(t))
		opts.jobReport = storageTestJobReport(t, jobReport)
		report, _, err := runStorageTest(t, opts)
		if err != nil {
			t.Fatal(err)
		}
		if idle := report.IdleJob; idle == nil || *idle != (storageJobReference{GCodeFileForm: "empty"}) {
			t.Fatalf("idle job = %+v", idle)
		}
		job := report.ApprovedJob
		if job == nil || job.GCodeFileForm != "plate_gcode" || job.Plate != 1 || job.PlatePreview == nil ||
			!job.PlatePreview.Usable || job.PlatePreview.Width != 3 || job.PlatePreview.Height != 2 {
			t.Fatalf("approved job = %+v", job)
		}
	})
	t.Run("does not replace the idle check", func(t *testing.T) {
		p := startStorageProbePrinter(t, "FINISH", "/data/Metadata/plate_1.gcode")
		f := newFakeStorage(t)
		opts := storageTestOptions(p, f)
		opts.jobReport = storageTestJobReport(t, jobReport)
		report, _, err := runStorageTest(t, opts)
		if err == nil || report.FailedStage != "not_idle" || len(f.calls) != 0 || report.IdleJob != nil {
			t.Fatalf("report = %+v, calls = %q, error = %v", report, f.calls, err)
		}
		if job := report.ApprovedJob; job == nil || job.Plate != 1 || job.PlatePreview != nil {
			t.Fatalf("approved job = %+v", job)
		}
	})
	t.Run("invalid reports stop before connecting", func(t *testing.T) {
		p := startStorageProbePrinter(t, "IDLE", "")
		f := newFakeStorage(t)
		for name, file := range map[string]string{
			"missing":        filepath.Join(t.TempDir(), "Private absent.json"),
			"directory":      t.TempDir(),
			"device":         os.DevNull,
			"empty":          storageTestJobReport(t, ""),
			"not JSON":       storageTestJobReport(t, "Private"),
			"two frames":     storageTestJobReport(t, jobReport+"\n"+jobReport),
			"no print":       storageTestJobReport(t, `{"info":{"command":"get_version"}}`),
			"capture record": storageTestJobReport(t, `{"type":"frame","payload":`+jobReport+`}`),
			"no gcode_file":  storageTestJobReport(t, `{"print":{"command":"push_status"}}`),
			"empty file":     storageTestJobReport(t, `{"print":{"gcode_file":""}}`),
			"wrong type":     storageTestJobReport(t, `{"print":{"gcode_file":7}}`),
			"oversized":      storageTestJobReport(t, jobReport+strings.Repeat(" ", mqttwire.MaxPayloadBytes)),
		} {
			opts := storageTestOptions(p, f)
			opts.jobReport = file
			var out bytes.Buffer
			err := runStorageProbe(t.Context(), opts, &out)
			if err == nil || out.Len() != 0 || !strings.HasPrefix(err.Error(), "-approved-job-report ") ||
				strings.Contains(err.Error(), "Private") {
				t.Errorf("%s: error = %v, output = %q", name, err, out.String())
			}
		}
		if len(f.calls) != 0 || len(p.recordedCommands()) != 0 {
			t.Fatalf("connected with an invalid report: %q %q", f.calls, p.recordedCommands())
		}
	})
}

func TestStorageProbePreviewUse(t *testing.T) {
	two := storageTestArchive(t, "Metadata/plate_1.png", "Metadata/plate_2.png")
	var oversized bytes.Buffer
	writer := zip.NewWriter(&oversized)
	entry, err := writer.Create("Metadata/plate_1.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(storageTestPNG(t, 2049, 1)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, slice string
		archive     []byte
		plate       int
		usable      bool
	}{
		{"named plate", "/a.gcode.3mf", two, 2, true},
		{"ambiguous sole plate", "/a.gcode.3mf", two, 0, false},
		{"missing plate", "/a.gcode.3mf", two, 3, false},
		{"oversized picture", "/a.gcode.3mf", oversized.Bytes(), 1, false},
		{"not previewed by the reader", "/a.3mf", two, 1, false},
	} {
		use := slicePreview(test.slice, test.archive, test.plate)
		if use.Usable != test.usable || !test.usable && use != (storagePreviewUse{}) {
			t.Errorf("%s: %+v", test.name, use)
		}
	}
}

// A listing at both of the reader's limits passes; one past either is refused.
func TestStorageProbeListingAtReaderLimits(t *testing.T) {
	p := startStorageProbePrinter(t, "IDLE", "")
	f := newFakeStorage(t)
	listing := f.listings["/cache"]
	for i := range ftps.X1CMaxListingEntries - 2 {
		listing += storageTestLine("-rw-rw-rw-", 1, fmt.Sprintf("Private %d", i))
	}
	f.listings["/cache"] = listing + strings.Repeat("\n", ftps.X1CMaxListingBytes-len(listing))
	if report, _, err := runStorageTest(t, storageTestOptions(p, f)); err != nil {
		t.Fatalf("report = %+v, error = %v", report, err)
	}
}

func TestStorageProbeStopsBeforeFTPS(t *testing.T) {
	for _, test := range []struct {
		name  string
		stage string
		setup func(*fakeProbePrinter, *storageProbeOptions)
	}{
		{"wrong pin", "mqtt_connect", func(_ *fakeProbePrinter, o *storageProbeOptions) { o.pin = strings.Repeat("ab", 32) }},
		{"other product", "product", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.version = storageTestVersion("Bambu Lab X1", storageTestSerial, storageTestFirmware)
		}},
		{"unhyphenated product", "product", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.version = storageTestVersion("Bambu Lab X1 Carbon", storageTestSerial, storageTestFirmware)
		}},
		{"serial mismatch", "identity", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.version = storageTestVersion("Bambu Lab X1-Carbon", "leaky-serial", storageTestFirmware)
		}},
		{"no OTA identity", "identity", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.version = []byte(`{"info":{"command":"get_version","module":[]}}`)
		}},
		{"firmware mismatch", "firmware", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.version = storageTestVersion("Bambu Lab X1-Carbon", storageTestSerial, "01.09.00.00")
		}},
		{"printing", "not_idle", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.statusFrames = [][]byte{[]byte(`{"print":{"command":"push_status","msg":0,"gcode_state":"RUNNING"}}`)}
		}},
		{"finished", "not_idle", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.statusFrames = [][]byte{[]byte(`{"print":{"command":"push_status","msg":0,"gcode_state":"FINISH"}}`)}
		}},
		{"failed", "not_idle", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.statusFrames = [][]byte{[]byte(`{"print":{"command":"push_status","msg":0,"gcode_state":"FAILED"}}`)}
		}},
		{"paused", "not_idle", func(p *fakeProbePrinter, _ *storageProbeOptions) {
			p.statusFrames = [][]byte{[]byte(`{"print":{"command":"push_status","msg":0,"gcode_state":"PAUSE"}}`)}
		}},
		{"delta only", "state", func(p *fakeProbePrinter, o *storageProbeOptions) {
			p.statusFrames = [][]byte{[]byte(`{"print":{"command":"push_status","msg":1,"gcode_state":"IDLE"}}`)}
			o.handshakeTimeout = 500 * time.Millisecond
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := startStorageProbePrinter(t, "IDLE", "")
			f := newFakeStorage(t)
			opts := storageTestOptions(p, f)
			test.setup(p, &opts)
			report, _, err := runStorageTest(t, opts)
			if err == nil || report.Result != "failed" || report.FailedStage != test.stage || report.FTPSOpened {
				t.Fatalf("report = %+v, error = %v", report, err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("FTPS used before verification: %q", f.calls)
			}
			identityStage := slices.Contains([]string{"product", "identity", "firmware"}, test.stage)
			if identityStage && (report.IdentityVerified || slices.Contains(p.recordedCommands(), "pushing.pushall")) {
				t.Fatalf("state requested before identity verification: %+v %q", report, p.recordedCommands())
			}
		})
	}
}

// storageTestFinishFrame is an unmarked, safely finished report after change. A nil value in change removes the
// field; a json.RawMessage("null") value reports it as null.
func storageTestFinishFrame(t *testing.T, change map[string]any) []byte {
	t.Helper()
	fields := map[string]any{
		"command": "push_status", "gcode_state": "FINISH", "gcode_file": "/data/Metadata/plate_1.gcode",
		"mc_percent": 100, "mc_remaining_time": 0, "bed_temper": 53, "bed_target_temper": 0,
		"nozzle_temper": 208, "nozzle_target_temper": 0, "print_error": 0, "hms": []any{},
	}
	for key, value := range change {
		if value == nil {
			delete(fields, key)
		} else {
			fields[key] = value
		}
	}
	frame, err := json.Marshal(map[string]any{"print": fields})
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestStorageProbeAcceptsSafelyFinishedPrint(t *testing.T) {
	fixture := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for name, frame := range map[string][]byte{
		"unmarked":    storageTestFinishFrame(t, nil),
		"marked full": storageTestFinishFrame(t, map[string]any{"msg": 0}),
		"numeric strings": storageTestFinishFrame(t, map[string]any{
			"mc_percent": "100", "mc_remaining_time": "0", "bed_target_temper": "0.0", "nozzle_target_temper": "0",
			"print_error": "0",
		}),
		"zero error codes": storageTestFinishFrame(t, map[string]any{
			"err": "0", "ap_err": 0, "mc_err": 0, "mc_print_error_code": 0,
		}),
		"X1C fixture":     fixture("x1c-finish.synthetic.json"),
		"X1C AMS fixture": fixture("x1c-ams-finish.synthetic.json"),
	} {
		t.Run(name, func(t *testing.T) {
			p := startStorageProbePrinter(t, "IDLE", "")
			p.statusFrames = [][]byte{frame}
			f := newFakeStorage(t)
			report, _, err := runStorageTest(t, storageTestOptions(p, f))
			if err != nil || report.Result != "ok" || report.PrinterState != "FINISH" || !report.IdentityVerified || !report.FTPSOpened {
				t.Fatalf("report = %+v, error = %v", report, err)
			}
		})
	}
}

func TestStorageProbeRejectsUnverifiedFinish(t *testing.T) {
	null := json.RawMessage("null")
	changes := map[string]map[string]any{
		"incomplete":           {"mc_percent": 99},
		"over complete":        {"mc_percent": 101},
		"fractional progress":  {"mc_percent": 99.9},
		"time remaining":       {"mc_remaining_time": 1},
		"negative remaining":   {"mc_remaining_time": -1},
		"bed heating":          {"bed_target_temper": 55},
		"nozzle heating":       {"nozzle_target_temper": 220},
		"nozzle fraction":      {"nozzle_target_temper": 0.5},
		"negative bed target":  {"bed_target_temper": -1},
		"print error":          {"print_error": 117538822},
		"HMS alert":            {"hms": []any{map[string]int{"attr": 117534720, "code": 131074}}},
		"err code":             {"err": "A07018006"},
		"AP error":             {"ap_err": 117538822},
		"MC error":             {"mc_err": 32774},
		"MC print error code":  {"mc_print_error_code": 32774},
		"empty err":            {"err": ""},
		"null err":             {"err": null},
		"non-numeric progress": {"mc_percent": "done"},
		"empty target":         {"bed_target_temper": ""},
		"boolean target":       {"nozzle_target_temper": false},
		"NaN target":           {"nozzle_target_temper": "NaN"},
		"non-list HMS":         {"hms": map[string]any{}},
	}
	for _, field := range []string{
		"mc_percent", "mc_remaining_time", "bed_target_temper", "nozzle_target_temper", "print_error", "hms",
	} {
		changes["missing "+field] = map[string]any{field: nil}
		changes["null "+field] = map[string]any{field: null}
	}
	// The telemetry parser rejects these as malformed before the finish check sees them.
	malformed := []string{"non-numeric progress", "empty target", "boolean target", "NaN target", "non-list HMS"}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			p := startStorageProbePrinter(t, "IDLE", "")
			p.statusFrames = [][]byte{storageTestFinishFrame(t, change)}
			f := newFakeStorage(t)
			report, _, err := runStorageTest(t, storageTestOptions(p, f))
			stage := "not_idle"
			if slices.Contains(malformed, name) {
				stage = "state"
			}
			if err == nil || report.FailedStage != stage || report.PrinterState != "" || report.FTPSOpened || len(f.calls) != 0 {
				t.Fatalf("report = %+v, calls = %q, error = %v", report, f.calls, err)
			}
		})
	}
}

// A safe FINISH report queued before pushall is skipped, so only a fresh one can admit the printer.
func TestStorageProbeIgnoresStaleFinish(t *testing.T) {
	// A large version reply keeps identification busy while the stale report is queued behind it.
	version := bytes.Replace(storageTestVersion("Bambu Lab X1-Carbon", storageTestSerial, storageTestFirmware),
		[]byte(`"module":[`), []byte(`"module":[`+strings.Repeat(`{"name":"pad"},`, 10000)), 1)
	for _, test := range []struct {
		name  string
		fresh [][]byte
		stage string
	}{
		{"nothing fresh", nil, "state"},
		{"fresh report is heating", [][]byte{storageTestFinishFrame(t, map[string]any{"bed_target_temper": 55})}, "not_idle"},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := startStorageProbePrinter(t, "IDLE", "")
			p.version = version
			p.postVersion = [][]byte{storageTestFinishFrame(t, nil)}
			p.statusFrames = test.fresh
			f := newFakeStorage(t)
			opts := storageTestOptions(p, f)
			opts.handshakeTimeout = time.Second
			report, _, err := runStorageTest(t, opts)
			if err == nil || report.FailedStage != test.stage || !report.IdentityVerified || len(f.calls) != 0 {
				t.Fatalf("report = %+v, calls = %q, error = %v", report, f.calls, err)
			}
		})
	}
}

func TestStorageProbeStorageFailures(t *testing.T) {
	leaky := errors.New("leaky dial tcp 127.0.0.1:990: 550 /cache/Private")
	file := func(f *fakeStorage, mode string, size int, name string) {
		f.listings["/cache"] = storageTestLine(mode, size, name)
	}
	for _, test := range []struct {
		name  string
		stage string
		setup func(*testing.T, *fakeStorage)
	}{
		{"open", "ftps_open", func(_ *testing.T, f *fakeStorage) { f.openErr = leaky }},
		{"list", "list", func(_ *testing.T, f *fakeStorage) { f.listErr = leaky }},
		{"listing bytes", "listing_limit", func(_ *testing.T, f *fakeStorage) {
			f.listings["/"] += strings.Repeat("\n", ftps.X1CMaxListingBytes+1-len(f.listings["/"]))
		}},
		{"listing entries", "listing_limit", func(_ *testing.T, f *fakeStorage) {
			f.listings["/"] += strings.Repeat(storageTestLine("-rw-rw-rw-", 1, "Private"), ftps.X1CMaxListingEntries)
		}},
		{"transport limit", "listing_limit", func(_ *testing.T, f *fakeStorage) {
			f.listErr = &ftps.X1CError{Stage: ftps.X1CStageTransfer, Err: ftps.ErrX1CLimit}
		}},
		{"total garbage", "listing_format", func(_ *testing.T, f *fakeStorage) { f.listings["/"] = "total Private\r\n" }},
		{"no media", "empty_listing", func(_ *testing.T, f *fakeStorage) { f.listings["/"] = "" }},
		{"DOS listing", "listing_format", func(_ *testing.T, f *fakeStorage) { f.listings["/"] = "01-02-26  03:04AM  <DIR>  Private\r\n" }},
		{"unusual separators", "listing_format", func(_ *testing.T, f *fakeStorage) {
			f.listings["/"] = "-rw-rw-rw-\v1\vowner\vgroup\v4\vJan\v02\v03:04\vPrivate\r\n"
		}},
		{"missing slice", "slice_missing", func(_ *testing.T, f *fakeStorage) { file(f, "-rw-rw-rw-", 4, "Private Other.3mf") }},
		{"duplicate name", "slice_ambiguous", func(_ *testing.T, f *fakeStorage) { f.listings["/cache"] += f.listings["/cache"] }},
		{"case variant only", "slice_missing", func(_ *testing.T, f *fakeStorage) {
			file(f, "-rw-rw-rw-", 4, "private job.gcode.3mf")
		}},
		{"case twin", "slice_ambiguous", func(_ *testing.T, f *fakeStorage) {
			f.listings["/cache"] += storageTestLine("-rw-rw-rw-", 4, "private job.gcode.3mf")
		}},
		{"padded name", "listing_format", func(_ *testing.T, f *fakeStorage) {
			file(f, "-rw-rw-rw-", 4, " Private Job.gcode.3mf")
		}},
		{"linked directory", "slice_type", func(_ *testing.T, f *fakeStorage) {
			f.listings["/"] = storageTestLine("lrwxrwxrwx", 4, "cache -> /Private")
		}},
		{"linked file", "slice_type", func(_ *testing.T, f *fakeStorage) {
			file(f, "lrwxrwxrwx", 4, "Private Job.gcode.3mf -> /Private")
		}},
		{"directory as slice", "slice_type", func(_ *testing.T, f *fakeStorage) { file(f, "drwxrwxrwx", 4, "Private Job.gcode.3mf") }},
		{"empty slice", "slice_size", func(_ *testing.T, f *fakeStorage) { file(f, "-rw-rw-rw-", 0, "Private Job.gcode.3mf") }},
		{"oversized slice", "slice_size", func(_ *testing.T, f *fakeStorage) { file(f, "-rw-rw-rw-", 16<<20+1, "Private Job.gcode.3mf") }},
		{"retrieve", "retrieve", func(_ *testing.T, f *fakeStorage) { f.retrieveErr = leaky }},
		{"short retrieve", "retrieve_size", func(_ *testing.T, f *fakeStorage) { f.archive = f.archive[:len(f.archive)-1] }},
		{"not a ZIP", "archive", func(_ *testing.T, f *fakeStorage) { f.archive = bytes.Repeat([]byte("x"), len(f.archive)) }},
		{"duplicate ZIP entry", "archive", func(t *testing.T, f *fakeStorage) {
			f.archive = storageTestArchive(t, "Metadata/plate_1.png", "Metadata/plate_1.png")
			file(f, "-rw-rw-rw-", len(f.archive), "Private Job.gcode.3mf")
		}},
		{"close", "close", func(_ *testing.T, f *fakeStorage) { f.closeErr = leaky }},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := startStorageProbePrinter(t, "IDLE", "")
			f := newFakeStorage(t)
			test.setup(t, f)
			report, _, err := runStorageTest(t, storageTestOptions(p, f))
			if err == nil || report.Result != "failed" || report.FailedStage != test.stage {
				t.Fatalf("report = %+v, error = %v", report, err)
			}
			if f.openErr == nil && f.calls[len(f.calls)-1] != "close" {
				t.Fatalf("session not closed: %q", f.calls)
			}
			retrieved := slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "retrieve ") })
			if retrieved != slices.Contains([]string{"retrieve", "retrieve_size", "archive", "close"}, test.stage) {
				t.Fatalf("unexpected RETR behavior: %q", f.calls)
			}
		})
	}
}

func TestStorageProbeReportsTransportFailure(t *testing.T) {
	negotiated := storageTransport{TLSVersion: "TLS 1.2", PassiveCommand: "EPSV", DataResumed: true}
	with := func(stage ftps.X1CStage, reply int, cause string) storageTransport {
		transport := negotiated
		transport.FailedStage, transport.ReplyCode, transport.Cause = stage, reply, cause
		return transport
	}
	for _, test := range []struct {
		name  string
		setup func(*fakeStorage)
		want  storageTransport
	}{
		{"open", func(f *fakeStorage) {
			f.openErr = &ftps.X1CError{Stage: ftps.X1CStageTLS, Err: ftps.ErrX1CPinMismatch}
		}, storageTransport{FailedStage: ftps.X1CStageTLS, Cause: "pin_mismatch"}},
		{"list", func(f *fakeStorage) {
			f.listErr = &ftps.X1CError{Stage: ftps.X1CStageCommand, Reply: 550}
		}, with(ftps.X1CStageCommand, 550, "")},
		{"retrieve", func(f *fakeStorage) {
			f.retrieveErr = &ftps.X1CError{Stage: ftps.X1CStageTransfer, Err: context.DeadlineExceeded}
		}, with(ftps.X1CStageTransfer, 0, "timeout")},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := startStorageProbePrinter(t, "IDLE", "")
			f := newFakeStorage(t)
			test.setup(f)
			report, _, err := runStorageTest(t, storageTestOptions(p, f))
			if err == nil || report.Transport == nil || *report.Transport != test.want {
				t.Fatalf("transport = %+v, error = %v", report.Transport, err)
			}
		})
	}
}

func TestStorageProbeRejectsArgumentsBeforeConnecting(t *testing.T) {
	p := startStorageProbePrinter(t, "IDLE", "")
	f := newFakeStorage(t)
	invalid := map[string]func(*storageProbeOptions){
		"missing firmware": func(o *storageProbeOptions) { o.firmware = "" },
		"bad firmware":     func(o *storageProbeOptions) { o.firmware = "latest" },
		"missing pin":      func(o *storageProbeOptions) { o.pin = "" },
		"bad serial":       func(o *storageProbeOptions) { o.serial = "a/b" },
		"bad address":      func(o *storageProbeOptions) { o.address = "ftps://printer" },
		"missing code":     func(o *storageProbeOptions) { o.codeFile = filepath.Join(t.TempDir(), "absent") },
	}
	for _, slice := range []string{
		"", "job.3mf", "/", "/cache/", "/cache/job.gcode", "/cache/../job.3mf", "//job.3mf", "/a/b/c/d/job.3mf",
		"/cache/*.3mf", "/cache/job[1].3mf", "/cache/{a}.3mf", "/[cache]/job.3mf", "/cache/%2e%2e/job.3mf",
		"/cache/a\r\nDELE x.3mf", `/cache\job.3mf`,
	} {
		invalid["slice "+slice] = func(o *storageProbeOptions) { o.slice = slice }
	}
	for name, change := range invalid {
		opts := storageTestOptions(p, f)
		change(&opts)
		var out bytes.Buffer
		if err := runStorageProbe(t.Context(), opts, &out); err == nil || out.Len() != 0 {
			t.Fatalf("%s: error = %v, output = %q", name, err, out.String())
		}
	}
	if len(f.calls) != 0 || len(p.recordedCommands()) != 0 {
		t.Fatalf("connected with invalid arguments: %q %q", f.calls, p.recordedCommands())
	}
}

func TestStorageProbeJobReferenceForms(t *testing.T) {
	for gcodeFile, want := range map[string]storageJobReference{
		"":                               {GCodeFileForm: "empty"},
		"/cache/a.gcode.3mf":             {GCodeFileForm: "absolute_path"},
		"cache/a.gcode.3mf":              {GCodeFileForm: "relative_path"},
		"a.gcode.3mf":                    {GCodeFileForm: "basename"},
		"/sdcard/a.gcode.3mf":            {GCodeFileForm: "basename_under_other_directory"},
		"b.gcode.3mf":                    {GCodeFileForm: "other"},
		"/data/Metadata/plate_2.gcode":   {GCodeFileForm: "plate_gcode", Plate: 2},
		"/data/Metadata/plate_0.gcode":   {GCodeFileForm: "other"},
		"/data/Metadata/plate_02.gcode":  {GCodeFileForm: "other"},
		"/data/Metadata/plate_3.gcode":   {GCodeFileForm: "plate_gcode", Plate: 3},
		"/data/OtherMetadata/plate_2.gc": {GCodeFileForm: "other"},
	} {
		if got := classifyGCodeFile(gcodeFile, "/cache/a.gcode.3mf"); *got != want {
			t.Errorf("%q: got %+v, want %+v", gcodeFile, *got, want)
		}
	}
}

func TestStorageProbeCLIFlagValidation(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "panda-connect-probe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"-probe-storage", "-inspect-certificate"}, "cannot be combined"},
		{[]string{"-probe-storage", "-capture-identity"}, "cannot be combined"},
		{[]string{"-approved-slice", "/a.3mf"}, "require -probe-storage"},
		{[]string{"-firmware", storageTestFirmware}, "require -probe-storage"},
		{[]string{"-approved-job-report", "report.json"}, "require -probe-storage"},
		{[]string{"-probe-storage", "-address", "192.0.2.1", "-serial", "X", "-firmware", storageTestFirmware}, "-approved-slice"},
	} {
		out, err := exec.Command(bin, test.args...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), test.want) {
			t.Fatalf("args %v: error = %v, output = %s", test.args, err, out)
		}
	}
}
