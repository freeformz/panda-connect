package bambu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

var (
	dispatchTokenRE  = regexp.MustCompile(`^[a-f0-9]{32}$`)
	dispatchSHA256RE = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func dispatchArchive(t *testing.T) []byte {
	t.Helper()
	return x1cArchive(t, map[string][]byte{
		"[Content_Types].xml":              []byte("types"),
		"3D/3dmodel.model":                 []byte("model"),
		"_rels/.rels":                      []byte("rels"),
		"Metadata/plate_1.gcode":           []byte("G1 X1 Y1\n"),
		"Metadata/model_settings.config":   []byte(`<config><plate><metadata key="plater_id" value="1"/><metadata key="plater_name" value="Synthetic"/><metadata key="gcode_file" value="Metadata/plate_1.gcode"/></plate></config>`),
		"Metadata/slice_info.config":       []byte(`<config><plate><metadata key="index" value="1"/><metadata key="printer_model_id" value="BL-P001"/><metadata key="nozzle_diameters" value="0.4"/><filament id="1" type="PLA" color="#112233" used_for_object="true" used_for_support="false" directly_used="true"/></plate></config>`),
		"Metadata/project_settings.config": []byte(`{"printer_model":"Bambu Lab X1 Carbon","nozzle_diameter":["0.4"],"filament_type":["PLA"],"filament_colour":["#112233"]}`),
	})
}

func dispatchReport(t *testing.T, state, task, subtask string) []byte {
	t.Helper()
	var envelope map[string]any
	if err := json.Unmarshal(fixture(t, "x1c-ams-finish.synthetic.json"), &envelope); err != nil {
		t.Fatal(err)
	}
	print := envelope["print"].(map[string]any)
	print["msg"], print["sdcard"], print["gcode_state"] = 0, true, state
	print["task_id"], print["subtask_id"], print["subtask_name"] = task, "0", subtask
	print["gcode_file"], print["print_error"], print["hms"] = "sample.gcode.3mf", 0, []any{}
	ams := print["ams"].(map[string]any)
	ams["ams_exist_bits"], ams["tray_exist_bits"], ams["tray_now"] = "3", "22", "255"
	result, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type dispatchFixture struct {
	printer *fakePrinter
	monitor *X1CMonitor
	card    *fakeX1CReader
	target  x1cdispatch.Target
	session connectorapi.Session
	path    string
	body    []byte
}

func newDispatchFixture(t *testing.T, enabled bool) *dispatchFixture {
	t.Helper()
	body := dispatchArchive(t)
	card := &fakeX1CReader{
		listings: map[string]string{"/": x1cLine("-", len(body), "sample.gcode.3mf")},
		files:    map[string][]byte{"/sample.gcode.3mf": body},
	}
	printer := x1cFake(t, "x1c-finish.synthetic.json")
	printer.report = dispatchReport(t, "FINISH", "4004", "0")
	var raw []byte
	if enabled {
		raw = []byte(`{"allow_print_dispatch":true,"read_only_storage":true,"timeout":"2s"}`)
	} else {
		raw = []byte(`{"read_only_storage":true,"timeout":"2s"}`)
	}
	driver, err := NewX1C(connectorapi.Spec{Config: raw})
	if err != nil {
		t.Fatal(err)
	}
	monitor := driver.(*X1CMonitor)
	monitor.openStorage = func(ctx context.Context, _, _, _ string) (x1cReader, error) { return card.open(ctx) }
	if err := monitor.UseDispatchData(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return &dispatchFixture{printer: printer, monitor: monitor, card: card, path: "/sdcard/sample.gcode.3mf", body: body,
		target: x1cdispatch.Target{Principal: "actor-1", DeviceID: "device-1", Serial: printer.serial, Epoch: 1,
			Recheck: func(context.Context) bool { return true }, ConfirmJob: func(_ context.Context, jobID string) bool { return jobID == "task:9009" }}}
}

func (f *dispatchFixture) connect(t *testing.T) {
	t.Helper()
	s, err := f.monitor.Connect(t.Context(), f.printer.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	f.session = s
	t.Cleanup(func() { _ = s.Close() })
}

func (f *dispatchFixture) startHandler(t *testing.T, ack bool) *atomic.Int32 {
	t.Helper()
	var starts atomic.Int32
	f.printer.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		starts.Add(1)
		var command, url, param, subtask, sequence string
		_ = json.Unmarshal(cmd["command"], &command)
		_ = json.Unmarshal(cmd["url"], &url)
		_ = json.Unmarshal(cmd["param"], &param)
		_ = json.Unmarshal(cmd["subtask_name"], &subtask)
		_ = json.Unmarshal(cmd["sequence_id"], &sequence)
		if command != "project_file" || url != "file:///sdcard/sample.gcode.3mf" || param != "Metadata/plate_1.gcode" || subtask == "" || sequence == "" || string(cmd["use_ams"]) != "true" || string(cmd["ams_mapping"]) != "[1]" {
			t.Errorf("unexpected project_file command: %s %s %s %s", command, url, param, subtask)
		}
		if !ack {
			return
		}
		f.printer.report = dispatchReport(t, "RUNNING", "9009", subtask)
		answerControl(f.printer, c, cmd, "success")
		_ = f.printer.sendTo(c, f.printer.report)
	}
	return &starts
}

func dispatchSelection() []x1cdispatch.Selection {
	return []x1cdispatch.Selection{{ID: 1, Source: "A2"}}
}

// dispatchOptions are the choices of a fresh review.
func dispatchOptions() *x1cdispatch.Options {
	return &x1cdispatch.Options{BedLeveling: true}
}

func dispatchStart(review x1cdispatch.Review) x1cdispatch.Start {
	return x1cdispatch.Start{Token: review.Token, SHA256: review.SHA256, Plate: review.Slice.Plate,
		Selections: dispatchSelection(), Options: dispatchOptions(), Confirm: "start"}
}

func TestX1CDispatchReviewStartFlow(t *testing.T) {
	f := newDispatchFixture(t, true)
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(f.body)
	if !dispatchTokenRE.MatchString(review.Token) || review.Path != f.path || review.Size != int64(len(f.body)) ||
		!dispatchSHA256RE.MatchString(review.SHA256) || review.SHA256 != hex.EncodeToString(digest[:]) || review.Slice.Plate != 1 ||
		review.Slice.Nozzle != "0.4" || len(review.Slice.Filaments) != 1 || len(review.Sources) != 2 {
		t.Fatalf("unsafe review: %+v", review)
	}
	starts := f.startHandler(t, true)
	sent := make(chan map[string]json.RawMessage, 1)
	answer := f.printer.control
	f.printer.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		sent <- cmd
		answer(c, cmd)
	}
	// Every choice differs from a fresh review's, so a dropped option cannot pass.
	result, err := f.monitor.Start(t.Context(), f.target, x1cdispatch.Start{Token: review.Token, SHA256: review.SHA256,
		Plate: 1, Selections: dispatchSelection(),
		Options: &x1cdispatch.Options{Timelapse: true, FlowCalibration: true}, Confirm: "start"})
	if err != nil || result.JobID != "task:9009" || starts.Load() != 1 {
		t.Fatalf("start: %+v %v commands=%d", result, err, starts.Load())
	}
	cmd := <-sent
	for key, want := range map[string]string{"timelapse": "true", "bed_leveling": "false", "auto_bed_leveling": "0",
		"flow_cali": "true", "extrude_cali_flag": "1", "vibration_cali": "false", "layer_inspect": "false"} {
		if string(cmd[key]) != want {
			t.Errorf("%s: got %s; want %s", key, cmd[key], want)
		}
	}
}

func TestX1CDispatchGatesAndValidation(t *testing.T) {
	t.Run("default disabled", func(t *testing.T) {
		f := newDispatchFixture(t, false)
		f.connect(t)
		if _, err := f.monitor.Review(t.Context(), f.target, f.path); err == nil {
			t.Fatal("review bypassed default gate")
		}
	})
	t.Run("storage disabled", func(t *testing.T) {
		if _, err := NewX1C(connectorapi.Spec{Config: []byte(`{"allow_print_dispatch":true,"timeout":"2s"}`)}); err == nil {
			t.Fatal("dispatch enabled without read-only storage")
		}
	})
	f := newDispatchFixture(t, true)
	f.connect(t)
	if _, err := f.monitor.Review(t.Context(), f.target, "/sdcard/nope.txt"); err == nil {
		t.Fatal("accepted malformed path")
	}
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	starts := f.startHandler(t, true)
	for _, request := range []x1cdispatch.Start{
		{Token: review.Token, SHA256: review.SHA256, Plate: 1, Selections: dispatchSelection(), Confirm: "start"},
		{Token: review.Token, SHA256: review.SHA256, Plate: 1, Selections: dispatchSelection(), Options: dispatchOptions(), Confirm: "START"},
		{Token: review.Token, SHA256: review.SHA256, Plate: 1, Selections: []x1cdispatch.Selection{{ID: 1, Source: "A1"}}, Options: dispatchOptions(), Confirm: "start"},
	} {
		if _, err := f.monitor.Start(t.Context(), f.target, request); err == nil {
			t.Fatal("accepted invalid start")
		}
	}
	if starts.Load() != 0 {
		t.Fatalf("invalid starts published: %d", starts.Load())
	}
}

func TestX1CDispatchReplayChangeAuthAndUncertainBlock(t *testing.T) {
	f := newDispatchFixture(t, true)
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	starts := f.startHandler(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := f.monitor.Start(ctx, f.target, x1cdispatch.Start{Token: review.Token, SHA256: review.SHA256, Plate: 1, Selections: dispatchSelection(), Options: dispatchOptions(), Confirm: "start"}); err == nil {
		t.Fatal("lost ACK succeeded")
	}
	if starts.Load() != 1 {
		t.Fatalf("lost ACK commands=%d", starts.Load())
	}
	if _, err := f.monitor.Start(t.Context(), f.target, x1cdispatch.Start{Token: review.Token, SHA256: review.SHA256, Plate: 1, Selections: dispatchSelection(), Options: dispatchOptions(), Confirm: "start"}); err == nil {
		t.Fatal("uncertain reservation was retried")
	}
	if starts.Load() != 1 {
		t.Fatalf("uncertain retry published: %d", starts.Load())
	}
}

func TestX1CDispatchCrossActorEpochAndChangedFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*x1cdispatch.Target)
	}{
		{"session", func(target *x1cdispatch.Target) { target.Serial = "X1C-OTHER" }},
		{"actor", func(target *x1cdispatch.Target) { target.Principal = "other" }},
		{"epoch", func(target *x1cdispatch.Target) { target.Epoch++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDispatchFixture(t, true)
			f.connect(t)
			review, err := f.monitor.Review(t.Context(), f.target, f.path)
			if err != nil {
				t.Fatal(err)
			}
			starts := f.startHandler(t, true)
			target := f.target
			tc.mutate(&target)
			if _, err := f.monitor.Start(t.Context(), target, x1cdispatch.Start{Token: review.Token, SHA256: review.SHA256, Plate: 1, Selections: dispatchSelection(), Options: dispatchOptions(), Confirm: "start"}); err == nil {
				t.Fatal("cross-session replay accepted")
			}
			if starts.Load() != 0 {
				t.Fatalf("replay published: %d", starts.Load())
			}
		})
	}
	f := newDispatchFixture(t, true)
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.card.files["/sample.gcode.3mf"] = append([]byte(nil), f.body...)
	f.card.files["/sample.gcode.3mf"][0] ^= 1
	starts := f.startHandler(t, true)
	if _, err := f.monitor.Start(t.Context(), f.target, x1cdispatch.Start{Token: review.Token, SHA256: review.SHA256, Plate: 1, Selections: dispatchSelection(), Options: dispatchOptions(), Confirm: "start"}); err == nil {
		t.Fatal("changed file accepted")
	}
	if starts.Load() != 0 {
		t.Fatalf("changed file published: %d", starts.Load())
	}
}

func TestX1CDispatchUnauthorizedAfterHashing(t *testing.T) {
	f := newDispatchFixture(t, true)
	f.connect(t)
	var checks atomic.Int32
	f.target.Recheck = func(context.Context) bool { return checks.Add(1) <= 1 }
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	starts := f.startHandler(t, true)
	if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); err == nil {
		t.Fatal("authorization loss after hashing accepted")
	}
	if starts.Load() != 0 {
		t.Fatalf("unauthorized start published: %d", starts.Load())
	}
}

func TestX1CDispatchConfirmJobUncertaintySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	f := newDispatchFixture(t, true)
	if err := f.monitor.UseDispatchData(dir); err != nil {
		t.Fatal(err)
	}
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.startHandler(t, true)
	f.target.ConfirmJob = func(context.Context, string) bool { return false }
	if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); !errors.Is(err, x1cdispatch.ErrUncertain) {
		t.Fatalf("unconfirmed host job: %v", err)
	}
	_ = f.session.Close()
	f.printer.report = dispatchReport(t, "FINISH", "4004", "Synthetic")
	driver, err := NewX1C(connectorapi.Spec{Config: []byte(`{"allow_print_dispatch":true,"read_only_storage":true,"timeout":"2s"}`)})
	if err != nil {
		t.Fatal(err)
	}
	monitor := driver.(*X1CMonitor)
	monitor.openStorage = func(ctx context.Context, _, _, _ string) (x1cReader, error) { return f.card.open(ctx) }
	if err := monitor.UseDispatchData(dir); err != nil {
		t.Fatal(err)
	}
	s, err := monitor.Connect(t.Context(), f.printer.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := monitor.Review(t.Context(), f.target, f.path); !errors.Is(err, x1cdispatch.ErrUncertain) {
		t.Fatalf("restart cleared uncertain journal: %v", err)
	}
}

func TestX1CDispatchConcurrentStartAndGenerationReplay(t *testing.T) {
	f := newDispatchFixture(t, true)
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var starts atomic.Int32
	f.printer.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		starts.Add(1)
		close(entered)
		<-release
		var subtask string
		_ = json.Unmarshal(cmd["subtask_name"], &subtask)
		f.printer.report = dispatchReport(t, "RUNNING", "9009", subtask)
		answerControl(f.printer, c, cmd, "success")
		_ = f.printer.sendTo(c, f.printer.report)
	}
	first := make(chan error, 1)
	go func() { _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); first <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first start was not published")
	}
	if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); err == nil {
		t.Fatal("concurrent start was accepted")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first start: %v", err)
	}
	if starts.Load() != 1 {
		t.Fatalf("published %d starts", starts.Load())
	}
}

func TestX1CDispatchDeltaReturnSameTelemetryInvalidatesReview(t *testing.T) {
	f := newDispatchFixture(t, true)
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	active := f.monitor.dispatch.lookup(f.target.Serial)
	active.s.dispatch.observe([]byte(`{"print":{"command":"push_status","gcode_state":"IDLE"}}`), nil, false, time.Now())
	active.s.dispatch.observe(dispatchReport(t, "FINISH", "4004", "Synthetic"), nil, true, time.Now())
	starts := f.startHandler(t, true)
	if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); err == nil {
		t.Fatal("stale generation was accepted")
	}
	if starts.Load() != 0 {
		t.Fatalf("stale generation published: %d", starts.Load())
	}
}

func TestX1CDispatchUploadControlAndRetirementContention(t *testing.T) {
	f := newDispatchFixture(t, true)
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	starts := f.startHandler(t, true)
	x1cUploadAdmission <- struct{}{}
	if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); err == nil {
		t.Fatal("upload contention accepted start")
	}
	<-x1cUploadAdmission
	active := f.monitor.dispatch.lookup(f.target.Serial)
	active.s.controlLock <- struct{}{}
	if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); err == nil {
		t.Fatal("control contention accepted start")
	}
	<-active.s.controlLock
	if starts.Load() != 0 {
		t.Fatalf("contention published: %d", starts.Load())
	}
	f.monitor.RetireCameras()
	if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); err == nil {
		t.Fatal("retired driver accepted start")
	}
	if starts.Load() != 0 {
		t.Fatalf("retired driver published: %d", starts.Load())
	}
}
