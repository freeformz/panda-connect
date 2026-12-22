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
	d.storageRoots = map[string]string{syntheticX1CFirmware: "/"}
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

func TestX1CBaselineNamesReadsWhateverTheSettings(t *testing.T) {
	for name, test := range map[string]struct{ optIn, verified bool }{
		"neither":        {false, false},
		"opt-in only":    {true, false},
		"firmware only":  {false, true},
		"opt-in and row": {true, true},
	} {
		d := NewX1CDriver(time.Second) // Holds the production firmware table.
		d.readOnlyStorage = test.optIn
		if test.verified {
			d.storageRoots = map[string]string{syntheticX1CFirmware: "/"}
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
		"production firmware table": {
			change:  func(_ *testing.T, d *X1CMonitor, _ *fakePrinter) { d.storageRoots = x1cVerifiedStorageRoots() },
			profile: stock,
		},
		"other verified firmware": {
			change: func(_ *testing.T, d *X1CMonitor, _ *fakePrinter) {
				d.storageRoots = map[string]string{"01.00.00.00": "/"}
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
	if roots := x1cVerifiedStorageRoots(); len(roots) != 0 {
		t.Fatalf("production firmware table must stay empty without an approved probe: %v", roots)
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
	for _, raw := range []string{`{"read_only_storage":"true"}`, `{"read_only_storage":1}`} {
		if _, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(raw)}); !fault.HasCode(err, InvalidConfig.Code()) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
}
