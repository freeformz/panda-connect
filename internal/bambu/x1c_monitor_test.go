package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/connectorapi/connectorapitest"
	"github.com/prusa3d/prusa-connect/sdk/driverwire"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

func x1cFake(t *testing.T, report string) *fakePrinter {
	t.Helper()
	return startModelFake(t, "X1C-TEST-001", "x1c-version.synthetic.json", report)
}

func TestX1CMonitorContract(t *testing.T) {
	connectorapitest.RunDriverContract(t, func(t *testing.T) connectorapitest.Subject {
		p := x1cFake(t, "x1c-finish.synthetic.json")
		return connectorapitest.Subject{
			Driver:      NewX1CDriver(time.Second),
			Endpoint:    p.endpoint,
			Connectable: true,
			SafeVerb:    VerbSendStateInfo,
		}
	})
}

func TestX1CMonitorContractOverWire(t *testing.T) {
	connectorapitest.RunDriverContract(t, func(t *testing.T) connectorapitest.Subject {
		p := x1cFake(t, "x1c-finish.synthetic.json")
		wireDriver, _, _, _ := startX1CWire(t, NewX1CDriver(time.Second))
		return connectorapitest.Subject{
			Driver:      wireDriver,
			Endpoint:    p.endpoint,
			Connectable: true,
			SafeVerb:    VerbSendStateInfo,
		}
	})
}

func TestX1CMonitorBaselineAndDialect(t *testing.T) {
	base := X1CBaseline()
	want := connectorapi.Set{
		VerbSendStateInfo:             {Flag: true},
		connectorapi.VerbFileUpload:   {Flag: true},
		connectorapi.VerbSendInfo:     {Flag: true},
		connectorapi.VerbSendFileInfo: {Flag: true},
		connectorapi.ArgumentKey(connectorapi.VerbSendFileInfo, "path"): {
			Flag: true, Kind: connectorapi.KindString, HasLimit: true, Limit: 1024,
		},
	}
	maps.Copy(want, x1cControlCapabilities())
	if !reflect.DeepEqual(base, want) {
		t.Fatalf("unexpected X1C baseline: %v", base)
	}
	// Returned baseline must be a fresh copy.
	delete(base, VerbSendStateInfo)
	if !X1CBaseline().Has(VerbSendStateInfo) {
		t.Fatal("mutating X1CBaseline affected subsequent calls")
	}

	d := X1CDialect()
	if err := connectorapi.ValidateDialect(d); err != nil {
		t.Fatalf("invalid X1C dialect: %v", err)
	}
	if d.Needs != connectorapi.NeedsAddress {
		t.Fatalf("dialect needs = %q, want %q", d.Needs, connectorapi.NeedsAddress)
	}
	if len(d.Models) != 1 || d.Models[0].Model != "X1 Carbon" || d.Models[0].Vendor != "Bambu Lab" {
		t.Fatalf("unexpected dialect models: %+v", d.Models)
	}
	for _, state := range d.States.States {
		want := []connectorapi.Capability{VerbSendStateInfo, connectorapi.VerbSendInfo, connectorapi.VerbSendFileInfo}
		switch state.Name {
		case "PRINTING":
			want = append(want, VerbPausePrint, VerbStopPrint)
		case "PAUSED":
			want = append(want, VerbResumePrint, VerbStopPrint)
		}
		if !reflect.DeepEqual(state.Accepts, want) {
			t.Fatalf("state %s accepts %v, want %v", state.Name, state.Accepts, want)
		}
	}
	for _, tr := range d.States.Transitions {
		if tr.Caused() {
			t.Fatalf("unexpected verb-caused transition: %+v", tr)
		}
	}
}

func TestParseNativeCamera(t *testing.T) {
	valid := "x1c:0f8b6e2a-4c1d-4e7a-9b3f-2a5d8c6e1f40"
	got, err := ParseNativeCamera(valid)
	if err != nil || got.Name != "x1c" || got.Device != "0f8b6e2a-4c1d-4e7a-9b3f-2a5d8c6e1f40" {
		t.Fatalf("ParseNativeCamera(%q) = %+v, %v", valid, got, err)
	}
	for _, value := range []string{"x1c", "X1C:" + got.Device, "x1c:" + strings.ToUpper(got.Device), "x_1c:" + got.Device,
		"x1c:0f8b6e2a-4c1d-5e7a-9b3f-2a5d8c6e1f40", "x1c:" + got.Device + ":extra"} {
		if _, err := ParseNativeCamera(value); !fault.HasCode(err, InvalidConfig.Code()) {
			t.Fatalf("ParseNativeCamera accepted %q: %v", value, err)
		}
	}
}

func TestX1CMonitorConfig(t *testing.T) {
	for _, raw := range []string{
		`{"timeout":"bad"}`,
		`{"timeout":"0s"}`,
		`{"stale_after":"-1s"}`,
		`{"timeout":12}`,
		`{"unknown":true}`,
		`{"native_camera":"x1c"}`,
		`{"native_camera":"X1C:0f8b6e2a-4c1d-4e7a-9b3f-2a5d8c6e1f40"}`,
		`{"timeout":"1s"}{}`,
		`[]`,
	} {
		if _, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(raw)}); !fault.HasCode(err, InvalidConfig.Code()) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
	for _, raw := range []string{``, `null`, `{}`, `{"timeout":"1s","stale_after":"3s"}`, `{"live_camera":true,"native_camera":"x1c:0f8b6e2a-4c1d-4e7a-9b3f-2a5d8c6e1f40"}`} {
		d, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(raw)})
		if err != nil {
			t.Fatalf("rejected %s: %v", raw, err)
		}
		if caps := d.(connectorapi.Outbound).Baseline(); !reflect.DeepEqual(caps, X1CBaseline()) {
			t.Fatalf("unexpected baseline for %s: %v", raw, caps)
		}
		if monitor, ok := d.(*X1CMonitor); ok && strings.Contains(raw, "native_camera") {
			if config, active := monitor.NativeCamera(); !active || config.Name != "x1c" {
				t.Fatalf("native camera = %+v active=%t", config, active)
			}
		}
	}
}

func TestX1CMonitorRejectsHostileOptions(t *testing.T) {
	p := x1cFake(t, "x1c-finish.synthetic.json")
	d := NewX1CDriver(time.Second)

	cases := map[string]map[string]string{
		"allow_uploads true":  {"allow_uploads": "true"},
		"allow_uploads false": {"allow_uploads": "false"},
		"print_manifest_file": {"print_manifest_file": "/nonexistent/manifest"},
		"ftps_port":           {"ftps_port": "990"},
		"unknown option":      {"enable_controls": "true"},
		"empty key":           {"": "x"},
		"both pin and ca":     {"ca_file": "/nonexistent/ca.pem"},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			opts := maps.Clone(p.endpoint.Options)
			maps.Copy(opts, extra)
			ep := connectorapi.Endpoint{Address: p.endpoint.Address, Options: opts}
			s, err := d.Connect(t.Context(), ep, d.Baseline())
			if s != nil {
				_ = s.Close()
			}
			if !fault.HasCode(err, InvalidConfig.Code()) {
				t.Fatalf("%s: got %v, want InvalidConfig", name, err)
			}
		})
	}
	if p.requests.Load() != 0 {
		t.Fatalf("hostile options contacted printer (%d requests)", p.requests.Load())
	}
}

func TestX1CMonitorRejectsUnexpectedModels(t *testing.T) {
	d := NewX1CDriver(time.Second)
	for name, product := range map[string]string{
		"H3C":          "Bambu Lab H3C",
		"A1 mini":      "Bambu Lab A1 mini",
		"P2S":          "Bambu Lab P2S",
		"unhyphenated": "Bambu Lab X1 Carbon",
		"unknown":      "Unknown Test Model",
	} {
		t.Run(name, func(t *testing.T) {
			p := x1cFake(t, "x1c-finish.synthetic.json")
			p.version = []byte(strings.ReplaceAll(string(p.version), X1CProductName, product))
			s, err := d.Connect(t.Context(), p.endpoint, d.Baseline())
			if s != nil {
				_ = s.Close()
			}
			if !fault.HasCode(err, DeviceUnreachable.Code()) {
				t.Fatalf("%s: got %v, want DeviceUnreachable", name, err)
			}
			if got := p.requests.Load(); got != 1 {
				t.Fatalf("%s: expected only get_version request, got %d", name, got)
			}
		})
	}
}

func TestX1CMonitorWireDeniesWriteAndFileInterfaces(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	wireDriver, host, _, _ := startX1CWire(t, NewX1CDriver(time.Second))

	// Even passing the full H3C profile must narrow to only send_state_info.
	h3cProfile := NewDriver(time.Second).Baseline()
	s, err := wireDriver.Connect(t.Context(), p.endpoint, h3cProfile)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	wantID := connectorapi.Identity{
		Vendor:   "Bambu Lab",
		Model:    "X1 Carbon",
		Serial:   "X1C-TEST-001",
		UnitUID:  "bambu:X1C-TEST-001",
		Firmware: connectorapi.NewFirmwareLabel("01.12.01.00"),
	}
	if s.Identity() != wantID {
		t.Fatalf("identity = %+v, want %+v", s.Identity(), wantID)
	}
	caps, epoch := s.Capabilities()
	if epoch != 1 || len(caps) != 1 || !caps.Has(VerbSendStateInfo) {
		t.Fatalf("unexpected wire capabilities: %v epoch=%d", caps, epoch)
	}
	if _, ok := s.(connectorapi.Filesystem); ok {
		t.Fatal("wire session exposes Filesystem")
	}
	if _, ok := s.(connectorapi.FileManager); ok {
		t.Fatal("wire session exposes FileManager")
	}
	if _, ok := s.(connectorapi.Transfers); ok {
		t.Fatal("wire session exposes Transfers")
	}

	// Verify state streaming and refresh over wire.
	state := readUntil(t, s.State(), "/state")
	if string(state["/state"]) != `"PRINTING"` || string(state[connectorapi.JobIDPath]) != `"task:2002"` {
		t.Fatalf("unexpected X1C state over wire: %s", state)
	}
	if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
		t.Fatalf("refresh failed over wire: %+v %v", result, err)
	}
	if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo, Args: map[string]string{"extra": "1"}}); !fault.HasCode(err, connectorapi.ArgumentUnknown.Code()) || result.OK {
		t.Fatalf("unexpected argument accepted: %+v %v", result, err)
	}
	for _, verb := range []connectorapi.Capability{
		VerbPausePrint, VerbResumePrint, VerbStopPrint, VerbNozzleTemperature, VerbBedTemperature,
		VerbStartPrint, connectorapi.VerbSendInfo, connectorapi.VerbSendFileInfo, connectorapi.VerbFileUpload,
	} {
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: verb})
		if result.OK || !fault.HasCode(err, connectorapi.CapabilityNotSupported.Code()) {
			t.Fatalf("wire session accepted %s: %+v %v", verb, result, err)
		}
	}

	// Direct RPC calls to optional file/transfer methods must return CodeNotSupported.
	for _, call := range []struct {
		method wirerpc.Method
		params any
	}{
		{driverwire.MethodStorages, driverwire.SessionParams{Session: 1}},
		{driverwire.MethodList, driverwire.PathParams{Session: 1, Path: "sdcard"}},
		{driverwire.MethodCreateFolder, driverwire.PathParams{Session: 1, Path: "sdcard/dir"}},
		{driverwire.MethodDeleteFile, driverwire.PathParams{Session: 1, Path: "sdcard/a"}},
		{driverwire.MethodDeleteFolder, driverwire.PathParams{Session: 1, Path: "sdcard/dir"}},
		{driverwire.MethodSend, driverwire.SendParams{Session: 1, Upload: 1, Path: "sdcard/a", Size: 1}},
	} {
		_, err := host.Call(t.Context(), call.method, call.params)
		var wireErr *wirerpc.Error
		if !errors.As(err, &wireErr) || wireErr.Code != driverwire.CodeNotSupported {
			t.Fatalf("%s returned %v, want CodeNotSupported (%d)", call.method, err, driverwire.CodeNotSupported)
		}
	}

	// Empty profile removes even send_state_info.
	emptySession, err := wireDriver.Connect(t.Context(), p.endpoint, connectorapi.Set{})
	if err != nil {
		t.Fatal(err)
	}
	defer emptySession.Close()
	if emptyCaps, _ := emptySession.Capabilities(); len(emptyCaps) != 0 {
		t.Fatalf("expected empty capabilities for empty profile, got %v", emptyCaps)
	}
	if _, err := emptySession.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); !fault.HasCode(err, connectorapi.CapabilityNotSupported.Code()) {
		t.Fatalf("empty profile allowed send_state_info: %v", err)
	}
}

func TestX1CMonitorWireDisconnectAndReconnect(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	wireDriver, _, _, _ := startX1CWire(t, NewX1CDriver(time.Second))

	s1, err := wireDriver.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	id := s1.Identity()
	state := readUntil(t, s1.State(), "/state")
	if string(state[connectorapi.JobIDPath]) != `"task:2002"` {
		t.Fatalf("unexpected initial job id: %s", state)
	}
	p.disconnect()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for {
		select {
		case _, open := <-s1.State():
			if !open {
				goto closed
			}
		case <-ctx.Done():
			t.Fatal("disconnect did not close wire session state channel")
		}
	}
closed:
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := wireDriver.Connect(t.Context(), p.endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if s2.Identity() != id {
		t.Fatalf("identity changed after reconnect: %+v != %+v", s2.Identity(), id)
	}
	state = readUntil(t, s2.State(), "/state")
	if string(state[connectorapi.JobIDPath]) != `"task:2002"` {
		t.Fatalf("job id changed after reconnect: %s", state)
	}
}

func TestX1CMonitorWireAMSAndExternalReconnect(t *testing.T) {
	p := x1cFake(t, "x1c-finish.synthetic.json")
	p.report = []byte(`{"print":{"command":"push_status","gcode_state":"IDLE","nozzle_temper":42,"nozzle_target_temper":0,"bed_temper":28,"bed_target_temper":0,"device":{"ctc":{"info":{"temp":30}}},"ams":{"ams_exist_bits":"3","tray_exist_bits":"f2","tray_now":"255","ams":[{"id":"0","tray":[{"id":"0"},{"id":"1","tray_type":"PLA","tray_color":"FFFFFFFF"},{"id":"2"},{"id":"3"}]},{"id":"1","tray":[{"id":"0","tray_type":"PLA","tray_color":"F9C1BDFF"},{"id":"1","tray_type":"PLA","tray_color":"3F5443FF"},{"id":"2","tray_type":"ABS","tray_color":"AF1685FF"},{"id":"3","tray_type":"PLA","tray_color":"B39B84FF"}]}]},"vt_tray":{"id":"255","tray_type":"PLA","tray_color":"0D6284FF"}}}`)
	wireDriver, _, _, _ := startX1CWire(t, NewX1CDriver(time.Second))

	hostState := make(map[string]json.RawMessage)
	apply := func(patches map[string]json.RawMessage) {
		for path, raw := range patches {
			if string(raw) == "null" {
				delete(hostState, path)
				continue
			}
			hostState[path] = raw
		}
	}

	s1, err := wireDriver.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	apply(readUntil(t, s1.State(), "/state"))
	if string(hostState["/temperature/chamber"]) != "30" {
		t.Fatalf("chamber = %s, want 30", hostState["/temperature/chamber"])
	}
	if string(hostState["/bambu/external_spool/active"]) != "false" {
		t.Fatalf("external active = %s, want false", hostState["/bambu/external_spool/active"])
	}
	tree := connectorapi.ReadTools(hostState)
	if tree.Tool("0").Feeder.SlotCount != 8 || *tree.Tool("0.0").Material != connectorapi.NoMaterial ||
		*tree.Tool("0.1").Material != "PLA" || tree.Tool("0.6").Reported.ColorRGBA != "#AF1685FF" {
		t.Fatalf("unexpected AMS tree over wire: %+v", tree)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// Reconnect after switching to external feed; retained host AMS fields must be cleared.
	p.report = []byte(`{"print":{"command":"push_status","gcode_state":"RUNNING","nozzle_temper":220,"nozzle_target_temper":220,"bed_temper":60,"bed_target_temper":60,"device":{"ctc":{"info":{"temp":31}}},"ams":{"ams_exist_bits":"0","tray_exist_bits":"0","tray_now":"254","ams":[]},"vt_tray":{"id":"255","tray_type":"PLA","tray_color":"0D6284FF"}}}`)
	s2, err := wireDriver.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	apply(readUntil(t, s2.State(), "/state"))
	if string(hostState["/temperature/chamber"]) != "31" || string(hostState["/bambu/external_spool/active"]) != "true" {
		t.Fatalf("unexpected external state after reconnect: chamber=%s active=%s", hostState["/temperature/chamber"], hostState["/bambu/external_spool/active"])
	}
	tree = connectorapi.ReadTools(hostState)
	head := tree.Tool("0")
	if head == nil || head.HasFeeder() || head.Feeder == nil || head.Feeder.SlotCount != 0 ||
		head.Material == nil || *head.Material != "PLA" || head.Reported.ColorRGBA != "#0D6284FF" ||
		len(tree.Slots("0")) != 0 || len(tree.Tools) != 1 {
		t.Fatalf("stale AMS state remained after external reconnect over wire: %+v head=%+v", tree.Tools, head)
	}
}

func TestX1CMonitorWireAMSRetryPauseResumeFinish(t *testing.T) {
	a2Frame := fixture(t, "x1c-ams-a2-running.synthetic.json")
	pauseFrame := fixture(t, "x1c-ams-b2-pause-hms.synthetic.json")
	resumedFrame := fixture(t, "x1c-ams-b2-resumed.synthetic.json")
	finishFrame := fixture(t, "x1c-ams-finish.synthetic.json")
	replaceTray := func(base []byte, trayNow, trayTar string, amsStatus int) []byte {
		var env map[string]any
		if err := json.Unmarshal(base, &env); err != nil {
			t.Fatal(err)
		}
		p := env["print"].(map[string]any)
		ams := p["ams"].(map[string]any)
		ams["tray_now"] = trayNow
		ams["tray_tar"] = trayTar
		p["ams_status"] = amsStatus
		out, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	retryUnload := replaceTray(a2Frame, "255", "5", 261)
	retryLoadB2 := replaceTray(a2Frame, "5", "5", 261)
	finalUnload := replaceTray(resumedFrame, "255", "255", 0)

	p := x1cFake(t, "x1c-ams-a2-running.synthetic.json")
	wireDriver, _, _, _ := startX1CWire(t, NewX1CDriver(time.Second))

	hostState := make(map[string]json.RawMessage)
	apply := func(t *testing.T, patches map[string]json.RawMessage) {
		t.Helper()
		for path, raw := range patches {
			if strings.Contains(path, "consumed_weight") ||
				strings.Contains(path, "odometer_") ||
				strings.Contains(path, "full_weight") ||
				strings.Contains(path, "material_package_instance/uuid") ||
				strings.Contains(path, "package/uuid") ||
				strings.Contains(path, "material/uuid") ||
				strings.Contains(path, "material/properties/") ||
				path == "/bambu/inventory_known" ||
				strings.HasPrefix(path, "/bambu/ams") ||
				strings.HasPrefix(path, "/ams") ||
				path == "/temperature/chamber_target" ||
				path == "/tools/0/feeder/type" ||
				path == "/tools/0/feeder/model" ||
				strings.Contains(path, "mmu_") ||
				strings.HasSuffix(path, "/remain") {
				t.Errorf("unexpected forbidden/inventory path over wire: %s = %s", path, raw)
			}
			if string(raw) == "null" {
				delete(hostState, path)
				continue
			}
			hostState[path] = raw
		}
	}
	check := func(t *testing.T, wantState, wantJobState, wantOutcome, wantPE, wantHMS string, wantActive connectorapi.ToolID) {
		t.Helper()
		if string(hostState["/state"]) != `"`+wantState+`"` ||
			string(hostState[connectorapi.JobStatePath]) != `"`+wantJobState+`"` ||
			string(hostState[connectorapi.JobOutcomePath]) != wantOutcome ||
			string(hostState[connectorapi.JobIDPath]) != `"task:4004"` ||
			string(hostState["/bambu/print_error"]) != wantPE ||
			string(hostState["/bambu/hms"]) != wantHMS ||
			string(hostState["/bambu/external_spool/active"]) != "false" {
			t.Fatalf("unexpected wire state: state=%s job_state=%s outcome=%s job_id=%s pe=%s hms=%s ext=%s",
				hostState["/state"], hostState[connectorapi.JobStatePath], hostState[connectorapi.JobOutcomePath],
				hostState[connectorapi.JobIDPath], hostState["/bambu/print_error"], hostState["/bambu/hms"],
				hostState["/bambu/external_spool/active"])
		}
		tree := connectorapi.ReadTools(hostState)
		if tree.Active != wantActive || tree.Tool("0").Feeder.SlotCount != 8 {
			t.Fatalf("unexpected wire AMS tree: active=%q head=%+v", tree.Active, tree.Tool("0"))
		}
	}

	// Session 1: A2 active -> retry unload 255 -> B2 active -> PAUSE with HMS feed failure.
	p.report = a2Frame
	s1, err := wireDriver.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	firstID := s1.Identity()
	apply(t, readUntil(t, s1.State(), "/state"))
	check(t, "PRINTING", "PRINTING", "", "0", "[]", "0.1")

	refresh := func(t *testing.T, s connectorapi.Session, frame []byte) {
		t.Helper()
		p.report = frame
		if res, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !res.OK {
			t.Fatalf("refresh failed: %+v %v", res, err)
		}
		apply(t, readUntil(t, s.State(), "/state"))
	}
	refresh(t, s1, retryUnload)
	check(t, "PRINTING", "PRINTING", "", "0", "[]", "0")
	refresh(t, s1, retryLoadB2)
	check(t, "PRINTING", "PRINTING", "", "0", "[]", "0.5")
	refresh(t, s1, pauseFrame)
	wantHMS := `[{"attr":117534720,"code":131074}]`
	check(t, "PAUSED", "PAUSED", "", "117538822", wantHMS, "0.5")
	// Even while PAUSED, control verbs must stay denied.
	for _, verb := range []connectorapi.Capability{VerbPausePrint, VerbResumePrint, VerbStopPrint} {
		if res, err := s1.Do(t.Context(), connectorapi.Command{Verb: verb}); res.OK || !fault.HasCode(err, connectorapi.CapabilityNotSupported.Code()) {
			t.Fatalf("paused wire session accepted %s: %+v %v", verb, res, err)
		}
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// Session 2: reconnect while still PAUSED; identity, job ID, error, HMS, and 0.5 remain stable.
	s2, err := wireDriver.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	if s2.Identity() != firstID {
		t.Fatalf("identity changed on paused reconnect: %+v != %+v", s2.Identity(), firstID)
	}
	apply(t, readUntil(t, s2.State(), "/state"))
	check(t, "PAUSED", "PAUSED", "", "117538822", wantHMS, "0.5")
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}

	// Session 3: reconnect after resume on B2 -> unload 255 -> FINISH with same job ID.
	p.report = resumedFrame
	s3, err := wireDriver.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if s3.Identity() != firstID {
		t.Fatalf("identity changed on resumed reconnect: %+v != %+v", s3.Identity(), firstID)
	}
	apply(t, readUntil(t, s3.State(), "/state"))
	check(t, "PRINTING", "PRINTING", "", "0", "[]", "0.5")
	refresh(t, s3, finalUnload)
	check(t, "PRINTING", "PRINTING", "", "0", "[]", "0")
	refresh(t, s3, finishFrame)
	check(t, "FINISHED", "FINISHED", `"finished"`, "0", "[]", "0")
}

type x1cWireRemote struct {
	baseline connectorapi.Set
	client   *driverwire.Client
	peer     driverwire.Peer
	gone     <-chan struct{}
}

func (r *x1cWireRemote) Baseline() connectorapi.Set { return r.baseline.Clone() }

func (r *x1cWireRemote) Connect(ctx context.Context, endpoint connectorapi.Endpoint, profile connectorapi.Set) (connectorapi.Session, error) {
	return r.client.Connect(ctx, r.peer, r.gone, endpoint, profile)
}

func startX1CWire(t *testing.T, driver connectorapi.Outbound) (*x1cWireRemote, *wirerpc.Conn, *driverwire.Client, *driverwire.Module) {
	t.Helper()
	hostEnd, childEnd := duplexPipes(t)
	client := driverwire.NewClient()
	hostMethods, childMethods := wirerpc.Methods{}, wirerpc.Methods{}
	host, err := wirerpc.NewConn(hostEnd, wirerpc.Options{Role: wirerpc.RoleHost, Methods: hostMethods})
	if err != nil {
		t.Fatal(err)
	}
	child, err := wirerpc.NewConn(childEnd, wirerpc.Options{Role: wirerpc.RoleChild, Methods: childMethods})
	if err != nil {
		t.Fatal(err)
	}
	module := driverwire.NewModule(child, nil)
	if err := module.Use(driver); err != nil {
		t.Fatal(err)
	}
	maps.Copy(hostMethods, client.Handlers())
	maps.Copy(childMethods, module.Handlers())

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		module.Close()
		cancel()
		_ = hostEnd.Close()
		_ = childEnd.Close()
	})
	go func() { _ = host.Serve(ctx) }()
	go func() { _ = child.Serve(ctx) }()
	return &x1cWireRemote{baseline: driver.Baseline(), client: client, peer: host, gone: host.Done()}, host, client, module
}

func duplexPipes(t *testing.T) (pipePair, pipePair) {
	t.Helper()
	hostReads, childWrites, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	childReads, hostWrites, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	return pipePair{hostReads, hostWrites}, pipePair{childReads, childWrites}
}

type pipePair struct{ r, w *os.File }

func (p pipePair) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p pipePair) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p pipePair) Close() error                { return errors.Join(p.r.Close(), p.w.Close()) }
