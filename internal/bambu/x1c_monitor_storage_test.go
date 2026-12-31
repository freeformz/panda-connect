package bambu

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/connectorapi/connectorapitest"
	"github.com/prusa3d/prusa-connect/sdk/driverwire"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

const syntheticX1CFirmware = "01.12.01.00"

// fakeX1CCard is a synthetic opener and reader. It records every open and read the driver makes.
type fakeX1CCard struct {
	mu    sync.Mutex
	opens [][3]string // address, pin, access code
	calls []string
	block bool // Open waits for cancellation.
}

func (c *fakeX1CCard) open(ctx context.Context, address, pin, accessCode string) (x1cReader, error) {
	c.mu.Lock()
	c.opens = append(c.opens, [3]string{address, pin, accessCode})
	block := c.block
	c.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c, nil
}

func (c *fakeX1CCard) List(path string, _ int64) ([]byte, error) {
	c.record("LIST " + path)
	return []byte("-rw-r--r-- 1 root root 1234 Jan 02 2026 model.gcode.3mf\r\n"), nil
}

func (c *fakeX1CCard) Retrieve(path string, _ int64) ([]byte, error) {
	c.record("RETR " + path)
	return nil, errors.New("no retrieval expected")
}

func (c *fakeX1CCard) Close() error { return nil }

func (c *fakeX1CCard) record(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

func (c *fakeX1CCard) recorded() ([][3]string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.opens), slices.Clone(c.calls)
}

func syntheticX1CStorage(card *fakeX1CCard) *X1CMonitor {
	d := NewX1CDriver(time.Second)
	d.readOnlyStorage = true
	d.openStorage = card.open
	return d
}

// x1cRefreshOnly is a connect profile that grants no file reads.
func x1cRefreshOnly() connectorapi.Set { return connectorapi.Set{VerbSendStateInfo: {Flag: true}} }

// grantedX1CReads is a connect profile granting both reads without the optional path argument.
func grantedX1CReads() connectorapi.Set {
	profile := x1cRefreshOnly()
	profile[connectorapi.VerbSendInfo] = connectorapi.Value{Flag: true}
	profile[connectorapi.VerbSendFileInfo] = connectorapi.Value{Flag: true}
	return profile
}

func TestX1CStorageContract(t *testing.T) {
	connectorapitest.RunDriverContract(t, func(t *testing.T) connectorapitest.Subject {
		p := x1cFake(t, "x1c-finish.synthetic.json")
		return connectorapitest.Subject{
			Driver: syntheticX1CStorage(&fakeX1CCard{}), Endpoint: p.endpoint, Connectable: true, SafeVerb: VerbSendStateInfo,
		}
	})
}

func TestX1CUploadEligibilityChecksProfileAndAddress(t *testing.T) {
	d := NewX1CDriver(time.Second)
	d.readOnlyStorage, d.allowUploads = true, true
	options := map[string]string{"tls_fingerprint": strings.Repeat("a", 64)}
	profile := connectorapi.Set{connectorapi.VerbFileUpload: {Flag: true}}
	if !d.uploadEligible(connectorapi.NewFirmwareLabel(syntheticX1CFirmware), "127.0.0.1:8883", options, profile) {
		t.Fatal("accepted eligibility was rejected")
	}
	firmware := connectorapi.NewFirmwareLabel(syntheticX1CFirmware)
	const address = "192.168.10.20:8883"
	if !d.uploadEligible(firmware, address, options, profile) {
		t.Fatal("private IPv4 endpoint was rejected")
	}
	if d.uploadEligible(firmware, address, options, nil) || d.uploadEligible(firmware, address, nil, profile) ||
		d.uploadEligible(connectorapi.NewFirmwareLabel("01.12.01.01"), address, options, profile) {
		t.Fatal("upload allowed without a profile grant, pin or verified firmware")
	}
	d.readOnlyStorage = false
	if d.uploadEligible(firmware, address, options, profile) {
		t.Fatal("upload allowed with storage disabled")
	}
	d.readOnlyStorage = true
	for name, address := range map[string]string{
		"hostname": "printer.local:8883", "mapped IPv6": "[::ffff:127.0.0.1]:8883", "public": "203.0.113.12:8883",
	} {
		if d.uploadEligible(connectorapi.NewFirmwareLabel(syntheticX1CFirmware), address, options, profile) {
			t.Fatalf("%s accepted", name)
		}
	}
	profile[connectorapi.VerbFileUploadSequential] = connectorapi.Value{Flag: true}
	if d.uploadEligible(connectorapi.NewFirmwareLabel(syntheticX1CFirmware), "127.0.0.1:8883", options, profile) {
		t.Fatal("sequential profile accepted")
	}
}

func TestX1CUploadGateRequiresModuleOptIn(t *testing.T) {
	card := &fakeX1CCard{}
	p := x1cFake(t, "x1c-finish.synthetic.json")
	d := syntheticX1CStorage(card)
	d.allowUploads = true
	wireDriver, _, _, _ := startX1CWire(t, d)
	s, err := wireDriver.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, ok := s.(connectorapi.Transfers); !ok {
		t.Fatal("eligible upload session exposes no Transfers")
	}
	caps, _ := s.Capabilities()
	if !caps.Has(connectorapi.VerbFileUpload) {
		t.Fatalf("eligible session lacks upload capability: %v", caps)
	}
	files, ok := s.(connectorapi.Filesystem)
	if !ok {
		t.Fatal("eligible upload session lacks Filesystem")
	}
	mounts, err := files.Storages(t.Context())
	if err != nil || len(mounts) != 1 || mounts[0].ReadOnly {
		t.Fatalf("eligible mount is not writable: %+v %v", mounts, err)
	}
	listing, err := files.List(t.Context(), "sdcard")
	if err != nil || listing.Directory.ReadOnly {
		t.Fatalf("eligible directory is not writable: %+v %v", listing, err)
	}

	running := x1cFake(t, "x1c-running.synthetic.json")
	dRunning := syntheticX1CStorage(&fakeX1CCard{})
	dRunning.allowUploads = true
	wireRunning, _, _, _ := startX1CWire(t, dRunning)
	sRunning, err := wireRunning.Connect(t.Context(), running.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	defer sRunning.Close()
	runningFiles := sRunning.(connectorapi.Filesystem)
	runningMounts, err := runningFiles.Storages(t.Context())
	if err != nil || len(runningMounts) != 1 || !runningMounts[0].ReadOnly {
		t.Fatalf("running mount unexpectedly writable: %+v %v", runningMounts, err)
	}

	up := connectorapi.Upload{Path: "sdcard/example.gcode.3mf", Content: x1cUploadContent{body: []byte("unread")}}
	if err := sRunning.(connectorapi.Transfers).Send(t.Context(), up); !fault.HasCode(err, connectorapi.TransferRefused.Code()) {
		t.Fatalf("running session should return a registered refusal: %v", err)
	}

	d2 := syntheticX1CStorage(&fakeX1CCard{})
	wireDriver2, _, _, _ := startX1CWire(t, d2)
	s2, err := wireDriver2.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, ok := s2.(connectorapi.Transfers); ok {
		t.Fatal("module-default session exposes Transfers")
	}
}

func TestX1CBaselineNamesReadsWhateverTheSettings(t *testing.T) {
	for name, test := range map[string]struct{ optIn, verified bool }{
		"neither":        {false, false},
		"opt-in only":    {true, false},
		"firmware only":  {false, true},
		"opt-in and row": {true, true},
	} {
		d := NewX1CDriver(time.Second) // Holds the production firmware table.
		d.readOnlyStorage = test.optIn
		if !test.verified {
			d.storageRoots = nil
		}
		baseline := d.Baseline()
		if !reflect.DeepEqual(baseline, X1CBaseline()) || !baseline.Has(connectorapi.VerbSendInfo) ||
			!baseline.Has(connectorapi.VerbSendFileInfo) {
			t.Errorf("%s: baseline %v", name, baseline.Verbs())
		}
	}
}

var x1cWriteVerbs = []connectorapi.Capability{
	VerbPausePrint, VerbResumePrint, VerbStopPrint, VerbNozzleTemperature, VerbBedTemperature, VerbStartPrint,
	connectorapi.VerbFileUpload, connectorapi.VerbCreateFolder, connectorapi.VerbDeleteFile, connectorapi.VerbDeleteFolder,
	connectorapi.VerbSendInfo, connectorapi.VerbSendFileInfo, // Served by Filesystem, never by Do.
}

func requireX1CDoRefuses(t *testing.T, s connectorapi.Session) {
	t.Helper()
	for _, verb := range x1cWriteVerbs {
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: verb, Args: map[string]string{"path": "sdcard/a"}})
		if result.OK || !fault.HasCode(err, connectorapi.CapabilityNotSupported.Code()) {
			t.Fatalf("session accepted %s: %+v %v", verb, result, err)
		}
	}
}

func requireWireNotSupported(t *testing.T, host *wirerpc.Conn, methods ...wirerpc.Method) {
	t.Helper()
	params := map[wirerpc.Method]any{
		driverwire.MethodStorages:     driverwire.SessionParams{Session: 1},
		driverwire.MethodList:         driverwire.PathParams{Session: 1, Path: "sdcard"},
		driverwire.MethodCreateFolder: driverwire.PathParams{Session: 1, Path: "sdcard/dir"},
		driverwire.MethodDeleteFile:   driverwire.PathParams{Session: 1, Path: "sdcard/a"},
		driverwire.MethodDeleteFolder: driverwire.PathParams{Session: 1, Path: "sdcard/dir"},
		driverwire.MethodSend:         driverwire.SendParams{Session: 1, Upload: 1, Path: "sdcard/a", Size: 1},
	}
	for _, method := range methods {
		_, err := host.Call(t.Context(), method, params[method])
		var wireErr *wirerpc.Error
		if !errors.As(err, &wireErr) || wireErr.Code != driverwire.CodeNotSupported {
			t.Fatalf("%s returned %v, want CodeNotSupported (%d)", method, err, driverwire.CodeNotSupported)
		}
	}
}

func TestX1CStorageEnabledOverWire(t *testing.T) {
	card := &fakeX1CCard{}
	p := x1cFake(t, "x1c-running.synthetic.json")
	wireDriver, host, _, _ := startX1CWire(t, syntheticX1CStorage(card))

	// The full H3C profile still narrows to refresh and the two reads.
	s, err := wireDriver.Connect(t.Context(), p.endpoint, NewDriver(time.Second).Baseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	caps, _ := s.Capabilities()
	want := []connectorapi.Capability{VerbSendStateInfo, connectorapi.VerbSendInfo, connectorapi.VerbSendFileInfo}
	if len(caps.Verbs()) != len(want) || slices.ContainsFunc(want, func(v connectorapi.Capability) bool { return !caps.Has(v) }) {
		t.Fatalf("unexpected capabilities: %v", caps)
	}
	files, ok := s.(connectorapi.Filesystem)
	if !ok {
		t.Fatal("eligible wire session exposes no Filesystem")
	}
	if _, ok := s.(connectorapi.FileManager); ok {
		t.Fatal("wire session exposes FileManager")
	}
	if _, ok := s.(connectorapi.Transfers); ok {
		t.Fatal("wire session exposes Transfers")
	}

	readUntil(t, s.State(), "/state")
	if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
		t.Fatalf("refresh failed: %+v %v", result, err)
	}
	requireX1CDoRefuses(t, s)
	requireWireNotSupported(t, host, driverwire.MethodCreateFolder, driverwire.MethodDeleteFile,
		driverwire.MethodDeleteFolder, driverwire.MethodSend)
	// Without a profile the wire module connects with the driver's own baseline, which is also what stock beta.4 sends.
	unprofiled, err := wireDriver.Connect(t.Context(), p.endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := unprofiled.(connectorapi.Filesystem); !ok {
		t.Fatal("driver baseline does not grant the reads")
	}
	if err := unprofiled.Close(); err != nil {
		t.Fatal(err)
	}
	if opens, _ := card.recorded(); len(opens) != 0 {
		t.Fatalf("storage opened before it was requested: %d", len(opens))
	}

	storages, err := files.Storages(t.Context())
	if err != nil || len(storages) != 1 || !storages[0].ReadOnly {
		t.Fatalf("unexpected storages: %+v %v", storages, err)
	}
	listing, err := files.List(t.Context(), storages[0].Name)
	if err != nil || !listing.Directory.Folder {
		t.Fatalf("unexpected listing: %+v %v", listing, err)
	}
	opens, calls := card.recorded()
	wantOpen := [3]string{"127.0.0.1:990", p.endpoint.Options["tls_fingerprint"], "test-code"}
	if len(opens) == 0 || slices.ContainsFunc(opens, func(o [3]string) bool { return o != wantOpen }) {
		t.Fatalf("unexpected storage opens: %q", opens)
	}
	if slices.ContainsFunc(calls, func(call string) bool { return call[:4] != "LIST" }) {
		t.Fatalf("directory browsing retrieved content: %v", calls)
	}
	// get_version, the initial pushall and one refresh, then get_version and pushall of the second session: no
	// rejected request reached the printer.
	if got := p.requests.Load(); got != 5 {
		t.Fatalf("printer received %d MQTT requests, want 5", got)
	}
}

func TestX1CStorageCancelledOnDisconnect(t *testing.T) {
	card := &fakeX1CCard{block: true}
	d := syntheticX1CStorage(card)
	d.driver.timeout = 5 * time.Second
	p := x1cFake(t, "x1c-running.synthetic.json")
	wireDriver, _, _, _ := startX1CWire(t, d)
	s, err := wireDriver.Connect(t.Context(), p.endpoint, grantedX1CReads())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	files, ok := s.(connectorapi.Filesystem)
	if !ok {
		t.Fatal("eligible wire session exposes no Filesystem")
	}
	finished := make(chan error, 1)
	go func() {
		_, err := files.List(t.Context(), "")
		if err == nil {
			_, err = files.List(t.Context(), "sdcard")
		}
		finished <- err
	}()
	deadline := time.After(2 * time.Second)
	for {
		if opens, _ := card.recorded(); len(opens) != 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("storage was never opened")
		case <-time.After(time.Millisecond):
		}
	}
	p.disconnect()
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("listing succeeded across a disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect did not cancel the storage open")
	}
}

func TestX1CStorageIneligibleOverWire(t *testing.T) {
	stock := X1CBaseline() // The whole declared baseline, as stock beta.4 sends it.
	sendInfoOnly := x1cRefreshOnly()
	sendInfoOnly[connectorapi.VerbSendInfo] = connectorapi.Value{Flag: true}
	for name, test := range map[string]struct {
		change  func(*testing.T, *X1CMonitor, *fakePrinter)
		profile connectorapi.Set
	}{
		"option off": {
			change:  func(_ *testing.T, d *X1CMonitor, _ *fakePrinter) { d.readOnlyStorage = false },
			profile: stock,
		},
		"option off without a profile": {
			change: func(_ *testing.T, d *X1CMonitor, _ *fakePrinter) { d.readOnlyStorage = false },
		},
		"non-root mapping": {
			change: func(_ *testing.T, d *X1CMonitor, _ *fakePrinter) {
				d.storageRoots[syntheticX1CFirmware] = "/cache"
			},
			profile: stock,
		},
		"neighboring firmware": {
			change: func(_ *testing.T, _ *X1CMonitor, p *fakePrinter) {
				p.version = []byte(strings.ReplaceAll(string(p.version), syntheticX1CFirmware, "01.12.01.01"))
			},
			profile: stock,
		},
		"CA-only endpoint":     {change: useCAOnly, profile: stock},
		"refresh-only profile": {profile: x1cRefreshOnly()},
		"send_info only":       {profile: sendInfoOnly},
	} {
		t.Run(name, func(t *testing.T) {
			card := &fakeX1CCard{}
			p := x1cFake(t, "x1c-running.synthetic.json")
			d := syntheticX1CStorage(card)
			if test.change != nil {
				test.change(t, d, p)
			}
			wireDriver, host, _, _ := startX1CWire(t, d)
			s, err := wireDriver.Connect(t.Context(), p.endpoint, test.profile)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if caps, _ := s.Capabilities(); len(caps) != 1 || !caps.Has(VerbSendStateInfo) {
				t.Fatalf("unexpected capabilities: %v", caps)
			}
			if _, ok := s.(connectorapi.Filesystem); ok {
				t.Fatal("ineligible session exposes Filesystem")
			}
			requireX1CDoRefuses(t, s)
			requireWireNotSupported(t, host, driverwire.MethodStorages, driverwire.MethodList,
				driverwire.MethodCreateFolder, driverwire.MethodDeleteFile, driverwire.MethodDeleteFolder, driverwire.MethodSend)
			if opens, _ := card.recorded(); len(opens) != 0 {
				t.Fatalf("ineligible session opened storage: %d", len(opens))
			}
			if got := p.requests.Load(); got != 2 {
				t.Fatalf("printer received %d MQTT requests, want get_version and pushall", got)
			}
		})
	}
}

func useCAOnly(t *testing.T, _ *X1CMonitor, p *fakePrinter) {
	t.Helper()
	leaf, err := x509.ParseCertificate(p.certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	delete(p.endpoint.Options, "tls_fingerprint")
	p.endpoint.Options["ca_file"] = caFile
}

func TestX1CStorageOptInConfig(t *testing.T) {
	if roots := x1cVerifiedStorageRoots(); len(roots) != 1 || roots[syntheticX1CFirmware] != "/" {
		t.Fatalf("unexpected production firmware mapping: %v", roots)
	}
	for raw, want := range map[string]bool{
		`{}`:                          false,
		`{"read_only_storage":false}`: false,
		`{"read_only_storage":true}`:  true,
	} {
		d, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(raw)})
		if err != nil {
			t.Fatalf("rejected %s: %v", raw, err)
		}
		if got := d.(*X1CMonitor).readOnlyStorage; got != want {
			t.Fatalf("%s: read_only_storage = %t", raw, got)
		}
	}
	for _, raw := range []string{`{"read_only_storage":"true"}`, `{"read_only_storage":1}`, `{"allow_uploads":"true"}`} {
		if _, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(raw)}); !fault.HasCode(err, InvalidConfig.Code()) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
}

func x1cMediaWire(t *testing.T, card *fakeX1CReader, staleAfter time.Duration) *x1cWireRemote {
	t.Helper()
	d := NewX1CDriver(5 * time.Second)
	d.readOnlyStorage = true
	d.driver.staleAfter = staleAfter
	d.openStorage = func(ctx context.Context, _, _, _ string) (x1cReader, error) { return card.open(ctx) }
	wire, _, _, _ := startX1CWire(t, d)
	return wire
}

func connectX1CMedia(t *testing.T, wire *x1cWireRemote, p *fakePrinter) (connectorapi.Session, connectorapi.Filesystem) {
	t.Helper()
	s, err := wire.Connect(t.Context(), p.endpoint, grantedX1CReads())
	if err != nil {
		t.Fatal(err)
	}
	files, ok := s.(connectorapi.Filesystem)
	if !ok {
		t.Fatal("eligible session lost its filesystem")
	}
	readUntil(t, s.State(), "/state")
	return s, files
}

// Send an unsolicited status report and wait for its state patch, not a refresh (which would replace the delta).
func pushX1CMedia(t *testing.T, p *fakePrinter, s connectorapi.Session, fields string) {
	t.Helper()
	pushX1CStatus(t, p, s, `{"print":{"command":"push_status","gcode_state":"IDLE",`+fields+`}}`)
}

func pushX1CStatus(t *testing.T, p *fakePrinter, s connectorapi.Session, frame string) {
	t.Helper()
	p.mu.Lock()
	for c := range p.connections {
		if err := p.sendTo(c, []byte(frame)); err != nil {
			p.mu.Unlock()
			t.Fatal(err)
		}
	}
	p.mu.Unlock()
	readUntil(t, s.State(), "/state")
}

func TestX1CStorageMediaOutInOutOverWire(t *testing.T) {
	card := &fakeX1CReader{listings: map[string]string{"/": ""}} // Empty LIST with or without a card.
	wire := x1cMediaWire(t, card, time.Minute)
	p := x1cFake(t, "x1c-running.synthetic.json")
	p.report = []byte(strings.Replace(string(p.report), `"sdcard":true`, `"sdcard":false`, 1))
	s, files := connectX1CMedia(t, wire, p)
	defer s.Close()
	absent := func() {
		t.Helper()
		before := card.recorded()
		if mounts, err := files.Storages(t.Context()); err != nil || len(mounts) != 0 {
			t.Fatalf("absent card mounts: %+v %v", mounts, err)
		}
		if root, err := files.List(t.Context(), ""); err != nil || !root.Directory.Folder || len(root.Entries) != 0 {
			t.Fatalf("absent card root: %+v %v", root, err)
		}
		for _, path := range []string{"sdcard", "sdcard/model.gcode.3mf"} {
			if _, err := files.List(t.Context(), path); !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
				t.Fatalf("absent card %s: %v", path, err)
			}
		}
		if got := card.recorded(); !slices.Equal(got, before) {
			t.Fatalf("touched FTPS with no card: %v", got)
		}
	}
	absent()
	pushX1CMedia(t, p, s, `"msg":1`)
	absent()
	pushX1CMedia(t, p, s, `"msg":1,"sdcard":true`)
	if mounts, err := files.Storages(t.Context()); err != nil || len(mounts) != 1 || !mounts[0].ReadOnly {
		t.Fatalf("inserted card mounts: %+v %v", mounts, err)
	}
	if listing, err := files.List(t.Context(), "sdcard"); err != nil || !listing.Directory.Folder || len(listing.Entries) != 0 {
		t.Fatalf("inserted empty card: %+v %v", listing, err)
	}
	if got := card.recorded(); !slices.Equal(got, []string{"OPEN", "LIST /", "CLOSE", "OPEN", "LIST /", "CLOSE"}) {
		t.Fatalf("inserted card probes: %v", got)
	}
	pushX1CMedia(t, p, s, `"msg":1,"sdcard":false`)
	absent()
	if got := p.requests.Load(); got != 2 {
		t.Fatalf("unexpected MQTT requests: %d", got)
	}
}

func TestX1CStorageMediaUnknownAndReconnectOverWire(t *testing.T) {
	card := &fakeX1CReader{listErr: errors.New("550 unavailable")}
	wire := x1cMediaWire(t, card, time.Minute)
	p := x1cFake(t, "x1c-running.synthetic.json")
	p.report = []byte(`{"print":{"command":"push_status","msg":0,"gcode_state":"IDLE"}}`)
	s, files := connectX1CMedia(t, wire, p)
	probe := func(files connectorapi.Filesystem) {
		t.Helper()
		before := len(card.recorded())
		if mounts, err := files.Storages(t.Context()); !fault.HasCode(err, connectorapi.ListingRefused.Code()) || len(mounts) != 0 {
			t.Fatalf("FTPS failure mistaken for card presence or absence: %+v %v", mounts, err)
		}
		if got := card.recorded()[before:]; !slices.Equal(got, []string{"OPEN", "LIST /", "CLOSE"}) {
			t.Fatalf("expected a fresh FTPS probe, got %v", got)
		}
	}
	probe(files)
	pushX1CStatus(t, p, s, `{"print":{"sdcard":false},"print":{"command":"push_status","msg":0,"gcode_state":"IDLE"}}`)
	probe(files)
	pushX1CMedia(t, p, s, `"msg":0,"SDCARD":false`)
	probe(files)
	for _, fields := range []string{`"msg":0`, `"msg":0,"sdcard":null`, `"msg":1,"sdcard":null`,
		`"msg":0,"sdcard":"false"`, `"msg":1,"sdcard":0`, `"msg":1,"sdcard":{}`, `"msg":0,"sdcard":true`} {
		pushX1CMedia(t, p, s, `"msg":1,"sdcard":false`)
		pushX1CMedia(t, p, s, fields)
		probe(files)
	}
	pushX1CMedia(t, p, s, `"msg":0,"sdcard":false`)
	if mounts, err := files.Storages(t.Context()); err != nil || len(mounts) != 0 {
		t.Fatalf("full report did not clear mount: %+v %v", mounts, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reconnected, fresh := connectX1CMedia(t, wire, p)
	defer reconnected.Close()
	probe(fresh)
}

func TestX1CStorageMediaExpiresOverWire(t *testing.T) {
	card := &fakeX1CReader{listings: map[string]string{"/": ""}}
	wire := x1cMediaWire(t, card, 500*time.Millisecond)
	p := x1cFake(t, "x1c-running.synthetic.json")
	s, files := connectX1CMedia(t, wire, p)
	defer s.Close()
	pushX1CMedia(t, p, s, `"msg":1,"sdcard":false`)
	if mounts, err := files.Storages(t.Context()); err != nil || len(mounts) != 0 {
		t.Fatalf("fresh absence ignored: %+v %v", mounts, err)
	}
	// Unrelated deltas keep the session alive but cannot extend the card observation.
	for range 6 {
		time.Sleep(100 * time.Millisecond)
		pushX1CMedia(t, p, s, `"msg":1`)
	}
	if mounts, err := files.Storages(t.Context()); !fault.HasCode(err, connectorapi.ListingRefused.Code()) || len(mounts) != 0 {
		t.Fatalf("stale absence did not make storage unavailable: %+v %v", mounts, err)
	}
	for _, path := range []string{"", "sdcard", "sdcard/model.gcode.3mf"} {
		if _, err := files.List(t.Context(), path); !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
			t.Fatalf("stale card %s: %v", path, err)
		}
	}
	if got := card.recorded(); len(got) != 0 {
		t.Fatalf("FTPS cannot clear a stale negative: %v", got)
	}
	if got := p.requests.Load(); got != 2 {
		t.Fatalf("unexpected MQTT polling: %d requests", got)
	}
	pushX1CMedia(t, p, s, `"msg":1,"sdcard":true`)
	if mounts, err := files.Storages(t.Context()); err != nil || len(mounts) != 1 {
		t.Fatalf("fresh insertion ignored: %+v %v", mounts, err)
	}
	if got := card.recorded(); !slices.Equal(got, []string{"OPEN", "LIST /", "CLOSE"}) {
		t.Fatalf("probes: %v", got)
	}
}

func TestX1CStorageMediaRemovalDuringReadOverWire(t *testing.T) {
	card := &fakeX1CReader{blockList: true, entered: make(chan struct{}, 1)}
	wire := x1cMediaWire(t, card, time.Minute)
	p := x1cFake(t, "x1c-running.synthetic.json")
	s, files := connectX1CMedia(t, wire, p)
	defer s.Close()
	finished := make(chan error, 1)
	go func() {
		_, err := files.List(t.Context(), "sdcard/model.gcode.3mf")
		finished <- err
	}()
	select {
	case <-card.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("LIST did not start")
	}
	pushX1CMedia(t, p, s, `"msg":1,"sdcard":false`)
	select {
	case err := <-finished:
		if !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
			t.Fatalf("pending file request: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("removal did not cancel LIST")
	}
	if got := card.recorded(); !slices.Equal(got, []string{"OPEN", "LIST /", "CLOSE"}) {
		t.Fatalf("removal commands: %v", got)
	}
}
