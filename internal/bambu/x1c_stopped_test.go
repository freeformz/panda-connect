package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/skaronator/panda-connect/internal/telemetry"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

type absent struct{}

// stoppedReport is a synthetic clean FAILED full report of task:4004, with fields replaced or, for absent, removed.
func stoppedReport(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	var envelope map[string]map[string]any
	if err := json.Unmarshal(dispatchReport(t, "FAILED", "4004", "0"), &envelope); err != nil {
		t.Fatal(err)
	}
	for key, value := range fields {
		if _, remove := value.(absent); remove {
			delete(envelope["print"], key)
			continue
		}
		envelope["print"][key] = value
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type stoppedProjector struct {
	parser  *telemetry.Standard
	tracker x1cStopped
}

func newStoppedProjector(t *testing.T) *stoppedProjector {
	t.Helper()
	model, ok := modelForProduct(X1CProductName)
	if !ok {
		t.Fatal("missing X1C profile")
	}
	return &stoppedProjector{parser: telemetry.NewStandard(model.monitor), tracker: x1cStopped{eligible: true}}
}

// apply returns the published /state ("" when the report publishes none) and the projection result.
func (p *stoppedProjector) apply(t *testing.T, frame []byte) (string, x1cStoppedResult) {
	t.Helper()
	patches, full, status, err := p.parser.Parse(frame)
	if err != nil || !status {
		t.Fatalf("parse: status=%t err=%v %s", status, err, frame)
	}
	result := p.tracker.project(frame, patches, full)
	return x1cPatch(result.patches, "/state"), result
}

func TestX1CStoppedNeedsExplicitCleanFullReport(t *testing.T) {
	for name, test := range map[string]struct {
		fields map[string]any
		want   string
	}{
		"clean task id":                  {nil, "STOPPED"},
		"clean subtask id":               {map[string]any{"subtask_id": "77"}, "STOPPED"},
		"clean start id":                 {map[string]any{"task_id": "0", "gcode_start_time": "1700000000"}, "STOPPED"},
		"clean unmarked snapshot":        {map[string]any{"msg": absent{}}, "STOPPED"},
		"float zero targets":             {map[string]any{"bed_target_temper": json.RawMessage("0.0")}, "STOPPED"},
		"string zero vendor fault":       {map[string]any{"ap_err": "0"}, "STOPPED"},
		"zero optional faults":           {map[string]any{"err_code": 0, "errno": "0"}, "STOPPED"},
		"no identity":                    {map[string]any{"task_id": "0"}, "ERROR"},
		"oversize identity":              {map[string]any{"task_id": strings.Repeat("9", 128)}, "ERROR"},
		"operator cancel alert":          {map[string]any{"print_error": 50348044}, "ERROR"},
		"other alert":                    {map[string]any{"print_error": 134184978}, "ERROR"},
		"string print_error":             {map[string]any{"print_error": "0"}, "ERROR"},
		"hms alert":                      {map[string]any{"hms": []any{map[string]any{"code": 1}}}, "ERROR"},
		"lens notice":                    {map[string]any{"hms": json.RawMessage(lensNotice)}, "ERROR"},
		"null err_code":                  {map[string]any{"err_code": nil}, "ERROR"},
		"err_code":                       {map[string]any{"err_code": 1}, "ERROR"},
		"errno":                          {map[string]any{"errno": 1}, "ERROR"},
		"bed heating":                    {map[string]any{"bed_target_temper": 55}, "ERROR"},
		"nozzle heating":                 {map[string]any{"nozzle_target_temper": 220}, "ERROR"},
		"string bed target":              {map[string]any{"bed_target_temper": "0"}, "ERROR"},
		"string nozzle target":           {map[string]any{"nozzle_target_temper": "0"}, "ERROR"},
		"finished is not stopped":        {map[string]any{"gcode_state": "FINISH"}, "FINISHED"},
		"idle is not stopped":            {map[string]any{"gcode_state": "IDLE"}, "IDLE"},
		"running is not stopped":         {map[string]any{"gcode_state": "RUNNING"}, "PRINTING"},
		"unknown word is not stopped":    {map[string]any{"gcode_state": "STOPPED"}, "UNKNOWN"},
		"lower-case word is not stopped": {map[string]any{"gcode_state": "failed"}, "UNKNOWN"},
	} {
		t.Run(name, func(t *testing.T) {
			if got, _ := newStoppedProjector(t).apply(t, stoppedReport(t, test.fields)); got != test.want {
				t.Fatalf("state = %q, want %q", got, test.want)
			}
		})
	}
	for _, key := range []string{"err", "ap_err", "mc_err", "mc_print_error_code", "print_error", "hms",
		"bed_target_temper", "nozzle_target_temper"} {
		for name, value := range map[string]any{"missing": absent{}, "null": nil} {
			t.Run(name+" "+key, func(t *testing.T) {
				got, _ := newStoppedProjector(t).apply(t, stoppedReport(t, map[string]any{key: value}))
				if got != "ERROR" {
					t.Fatalf("state = %q, want ERROR", got)
				}
			})
		}
	}
	t.Run("unverified firmware", func(t *testing.T) {
		p := newStoppedProjector(t)
		p.tracker.eligible = false
		if got, _ := p.apply(t, stoppedReport(t, nil)); got != "ERROR" {
			t.Fatalf("state = %q, want ERROR", got)
		}
	})
}

func TestX1CStoppedRetainsFailedJob(t *testing.T) {
	_, result := newStoppedProjector(t).apply(t, stoppedReport(t, nil))
	for path, want := range map[string]string{
		"/state": `"STOPPED"`, connectorapi.JobStatePath: `"ERROR"`, connectorapi.JobOutcomePath: `"failed"`,
		connectorapi.JobIDPath: `"task:4004"`, "/bambu/gcode_state": `"FAILED"`, "/bambu/print_error": `0`,
		"/bambu/hms": `[]`, "/temperature/bed_target": `0`, "/tools/0/nozzle_target_temp": `0`,
	} {
		i := slices.IndexFunc(result.patches, func(p connectorapi.StatePatch) bool { return p.Path == path })
		if i < 0 || string(result.patches[i].Value) != want {
			t.Errorf("%s = %v, want %s", path, i, want)
		}
	}
}

func TestX1CStoppedDeltas(t *testing.T) {
	delta := func(fields string) []byte {
		return []byte(`{"print":{"command":"push_status","msg":1` + fields + `}}`)
	}
	for name, fields := range map[string]string{
		"nothing":               ``,
		"temperature":           `,"bed_temper":30`,
		"same state":            `,"gcode_state":"FAILED"`,
		"same identity":         `,"task_id":"4004"`,
		"explicit clean fields": `,"print_error":0,"hms":[],"bed_target_temper":0,"nozzle_target_temper":0`,
	} {
		t.Run("benign "+name, func(t *testing.T) {
			p := newStoppedProjector(t)
			p.apply(t, stoppedReport(t, nil))
			got, result := p.apply(t, delta(fields))
			if got == "ERROR" || !p.tracker.verified || result.refresh && fields == "" {
				t.Fatalf("revoked: state=%q %+v", got, result)
			}
		})
	}
	for name, fields := range map[string]string{
		"alert":            `,"print_error":50348044`,
		"string error":     `,"print_error":"0"`,
		"null error":       `,"print_error":null`,
		"hms":              `,"hms":[{"code":1}]`,
		"null hms":         `,"hms":null`,
		"err":              `,"err":"1"`,
		"ap_err":           `,"ap_err":1`,
		"mc_err":           `,"mc_err":1`,
		"mc print error":   `,"mc_print_error_code":"1"`,
		"err_code":         `,"err_code":1`,
		"errno":            `,"errno":1`,
		"null errno":       `,"errno":null`,
		"bed target":       `,"bed_target_temper":55`,
		"nozzle target":    `,"nozzle_target_temper":220`,
		"null target":      `,"nozzle_target_temper":null`,
		"string target":    `,"bed_target_temper":"0"`,
		"new task":         `,"task_id":"9009"`,
		"new subtask":      `,"subtask_id":"5"`,
		"new start":        `,"gcode_start_time":"1700000001"`,
		"new name":         `,"subtask_name":"Other"`,
		"new file":         `,"gcode_file":"other.gcode.3mf"`,
		"new vendor job":   `,"job_id":"8"`,
		"preparing":        `,"gcode_state":"PREPARE"`,
		"finished":         `,"gcode_state":"FINISH"`,
		"idle":             `,"gcode_state":"IDLE"`,
		"empty state word": `,"gcode_state":""`,
	} {
		t.Run("adverse "+name, func(t *testing.T) {
			p := newStoppedProjector(t)
			p.apply(t, stoppedReport(t, nil))
			got, first := p.apply(t, delta(fields))
			if x1cStoppedDirty(dispatchFields(delta(fields))) && first.refresh {
				t.Fatal("a fault or heat asked for a full report")
			}
			if got == "" || got == "STOPPED" || p.tracker.verified {
				t.Fatalf("not revoked: state=%q", got)
			}
			// Neither repeating FAILED nor clearing the fault in a delta verifies again.
			got, result := p.apply(t, delta(`,"gcode_state":"FAILED","print_error":0,"hms":[],"err":"0","ap_err":0,"mc_err":0,`+
				`"mc_print_error_code":0,"err_code":0,"errno":0,"bed_target_temper":0,"nozzle_target_temper":0`))
			// The change itself, or the change back, asks for the full report that may verify again.
			if got != "ERROR" || p.tracker.verified || !first.refresh && !result.refresh {
				t.Fatalf("a delta renewed STOPPED: state=%q %+v", got, result)
			}
			if got, _ := p.apply(t, stoppedReport(t, nil)); got != "STOPPED" {
				t.Fatalf("new full report = %q", got)
			}
		})
	}
	t.Run("alert cleared by delta asks for a full report", func(t *testing.T) {
		p := newStoppedProjector(t)
		p.apply(t, stoppedReport(t, map[string]any{"print_error": 50348044}))
		got, result := p.apply(t, delta(`,"print_error":0`))
		if got != "" || !result.refresh || p.tracker.verified {
			t.Fatalf("state=%q %+v", got, result)
		}
	})
	t.Run("another job does not inherit", func(t *testing.T) {
		p := newStoppedProjector(t)
		p.apply(t, stoppedReport(t, nil))
		if _, result := p.apply(t, stoppedReport(t, nil)); result.changed {
			t.Fatal("same job reported as changed")
		}
		if got, result := p.apply(t, stoppedReport(t, map[string]any{"task_id": "5005"})); got != "STOPPED" || !result.changed {
			t.Fatalf("other job: state=%q %+v", got, result)
		}
		if got, _ := p.apply(t, stoppedReport(t, map[string]any{"task_id": "6006", "hms": absent{}})); got != "ERROR" {
			t.Fatalf("unverified job inherited %q", got)
		}
	})
}

func TestX1CStoppedRecoveryAfterTypeChange(t *testing.T) {
	for _, key := range []string{"print_error", "bed_target_temper", "nozzle_target_temper", "job_id"} {
		t.Run(key, func(t *testing.T) {
			p := newStoppedProjector(t)
			p.apply(t, stoppedReport(t, map[string]any{"job_id": "8"}))
			delta := func(raw string, refresh bool) {
				frame := []byte(`{"print":{"command":"push_status","msg":1,"` + key + `":` + raw + `}}`)
				if _, r := p.apply(t, frame); p.tracker.verified || r.refresh != refresh {
					t.Fatalf("delta %s: verified=%t refresh=%t", raw, p.tracker.verified, r.refresh)
				}
			}
			if key == "job_id" {
				delta("8", true)
				delta("8", false)
			} else {
				delta(`"0"`, false)
				delta("0", true)
				delta("0", false)
			}
		})
	}
}

func TestX1CStoppedRefreshesOnlyOnChange(t *testing.T) {
	delta := func(fields string) []byte {
		return []byte(`{"print":{"command":"push_status","msg":1` + fields + `}}`)
	}
	p := newStoppedProjector(t)
	dirty := stoppedReport(t, map[string]any{"print_error": 50348044})
	p.apply(t, dirty)
	asks := func(fields string, want bool) {
		t.Helper()
		if _, result := p.apply(t, delta(fields)); result.refresh != want {
			t.Fatalf("delta %q: refresh = %t, want %t", fields, result.refresh, want)
		}
	}
	// Unchanged evidence, in any spelling, never asks, however often it repeats.
	for range 3 {
		asks(`,"gcode_state":"FAILED"`, false)
		asks(`,"err":0,"ap_err":"0","bed_target_temper":0.0,"hms":[ ],"task_id":"4004"`, false)
		p.apply(t, dirty)
	}
	// A clearing delta asks once, even while every full report still shows the alert.
	asks(`,"print_error":0`, true)
	for range 3 {
		p.apply(t, dirty)
		asks(`,"gcode_state":"FAILED","print_error":0`, false)
	}
	// Actual changes ask again: the alert returning and clearing, and another job.
	asks(`,"print_error":134184978`, false)
	asks(`,"print_error":0`, true)
	asks(`,"task_id":"5005"`, true)
	asks(`,"task_id":"5005"`, false)
	asks(`,"gcode_state":"PREPARE"`, false)
	asks(`,"gcode_state":"FAILED"`, true)
	asks(`,"gcode_state":"FAILED"`, false)
}

func TestX1CWireStoppedUnchangedDeltasRequestNothing(t *testing.T) {
	p := x1cFake(t, "x1c-finish.synthetic.json")
	p.report = stoppedReport(t, map[string]any{"print_error": 50348044})
	d, err := NewX1C(connectorapi.Spec{Config: []byte(`{"timeout":"2s"}`)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.(*X1CMonitor).Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	waitState(t, s, "ERROR")
	before := p.requests.Load()
	p.mu.Lock()
	connections := make([]*fakeConnection, 0, len(p.connections))
	for c := range p.connections {
		connections = append(connections, c)
	}
	p.mu.Unlock()
	for _, c := range connections {
		for range 5 {
			_ = p.sendTo(c, []byte(`{"print":{"command":"push_status","msg":1,"gcode_state":"FAILED"}}`))
		}
		_ = p.sendTo(c, []byte(`{"print":{"command":"push_status","msg":1,"nozzle_temper":31}}`))
	}
	// The temperature shows that the preceding deltas were handled. Allow a mistaken request time to arrive.
	for deadline := time.After(time.Second); ; {
		select {
		case patch := <-s.State():
			if patch.Path != "/tools/0/nozzle_temp" || string(patch.Value) != "31" {
				continue
			}
		case <-deadline:
			t.Fatal("deltas were not handled")
		}
		break
	}
	time.Sleep(200 * time.Millisecond)
	if got := p.requests.Load(); got != before {
		t.Fatalf("unchanged deltas made %d requests", got-before)
	}
}

func TestX1CStrongJobID(t *testing.T) {
	for id, want := range map[string]bool{
		"task:4004": true, "subtask:7": true, "start:1700000000": true,
		"": false, "task:": false, "task:0": false, "task:null": false, "task: ": false, "job:1": false, "4004": false,
		"task: 0": false, "task:0 ": false, "subtask:\t0\n": false, "start: null ": false, "task:\u00a00": false,
		"task: 5":                          false,
		"task:" + strings.Repeat("1", 123): true, "task:" + strings.Repeat("1", 124): false, "task:\xff": false,
	} {
		if X1CStrongJobID(id) != want {
			t.Errorf("X1CStrongJobID(%q) = %t", id, !want)
		}
	}
}

func TestX1CStoppedDialect(t *testing.T) {
	for _, state := range X1CDialect().States.States {
		if state.Name != "STOPPED" {
			continue
		}
		want := []connectorapi.Capability{VerbSendStateInfo, connectorapi.VerbSendInfo, connectorapi.VerbSendFileInfo}
		if !slices.Equal(state.Accepts, want) {
			t.Fatalf("STOPPED accepts %v", state.Accepts)
		}
		for _, state := range dialect().States.States {
			if state.Name == "STOPPED" {
				t.Fatal("STOPPED leaked into the other models' dialect")
			}
		}
		return
	}
	t.Fatal("X1C dialect lacks STOPPED")
}

// waitState reads until /state carries want.
func waitState(t *testing.T, s connectorapi.Session, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	for {
		select {
		case patch, open := <-s.State():
			if !open {
				t.Fatalf("stream ended before %s", want)
			}
			if patch.Path == "/state" && string(patch.Value) == `"`+want+`"` {
				return
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for state %s", want)
		}
	}
}

func TestX1CWireStoppedProjectionAndRecovery(t *testing.T) {
	p, wire := x1cControlWire(t, true)
	p.report = stoppedReport(t, map[string]any{"print_error": 50348044})
	s := connectX1CControl(t, p, wire, X1CBaseline())
	waitState(t, s, "ERROR")

	// The operator clears the alert at the printer. Only a delta says so; the driver asks for a full report.
	p.report = stoppedReport(t, nil)
	p.mu.Lock()
	connections := make([]*fakeConnection, 0, len(p.connections))
	for c := range p.connections {
		connections = append(connections, c)
	}
	p.mu.Unlock()
	send := func(frame string) {
		for _, c := range connections {
			_ = p.sendTo(c, []byte(frame))
		}
	}
	send(`{"print":{"command":"push_status","msg":1,"print_error":0,"hms":[]}}`)
	waitState(t, s, "STOPPED")

	p.quiet.Store(true)
	send(`{"print":{"command":"push_status","msg":1,"hms":[{"code":1}]}}`)
	waitState(t, s, "ERROR")
}

func TestX1CWireStoppedNeedsVerifiedFirmware(t *testing.T) {
	p, wire := x1cControlWire(t, true)
	p.version = []byte(strings.ReplaceAll(string(p.version), "01.12.01.00", "01.08.02.00"))
	p.report = stoppedReport(t, nil)
	s := connectX1CControl(t, p, wire, X1CBaseline())
	waitState(t, s, "ERROR")
}

func TestX1CWireStopAcknowledgementAcrossProjection(t *testing.T) {
	for name, test := range map[string]struct {
		printError int
		want       string
	}{"clean FAILED": {0, "STOPPED"}, "numeric task-canceled": {50348044, "ERROR"}} {
		t.Run(name, func(t *testing.T) {
			p, wire := x1cControlWire(t, true)
			p.report = stoppedReport(t, map[string]any{"gcode_state": "RUNNING"})
			var dispatched atomic.Int32
			p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
				dispatched.Add(1)
				p.report = stoppedReport(t, map[string]any{"print_error": test.printError})
				_ = p.sendTo(c, p.report)
				answerControl(p, c, cmd, "success")
			}
			s := connectX1CControl(t, p, wire, X1CBaseline())
			token, job, _ := controlState(t, s)
			result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)})
			if err != nil || !result.OK || dispatched.Load() != 1 || job != "task:4004" {
				t.Fatalf("stop: %+v %v dispatches=%d job=%q", result, err, dispatched.Load(), job)
			}
			waitState(t, s, test.want)
		})
	}
}

func TestX1CStoppedUploadGate(t *testing.T) {
	body := x1cValidUpload(t)
	send := func(t *testing.T, s *x1cStorage) (*x1cUploadFakeWriter, error) {
		t.Helper()
		writer := &x1cUploadFakeWriter{files: map[string][]byte{}}
		tx := newX1CTransfers(s, func(context.Context) (x1cWriter, error) { return writer, nil })
		return writer, tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}})
	}
	observe := func(s *x1cStorage, state string) {
		s.media.observeReport([]byte(`{"print":{"sdcard":true}}`), true, time.Now().Add(time.Minute), []byte(`"`+state+`"`))
	}
	stopped := func() *x1cStorage {
		s := readyUploadStorage(nil)
		observe(s, "STOPPED")
		return s
	}
	t.Run("requires a new full report", func(t *testing.T) {
		s := stopped()
		var refreshes int
		s.refreshUpload = func(context.Context) error { refreshes++; observe(s, "STOPPED"); return nil }
		if _, err := send(t, s); err != nil || refreshes != 1 {
			t.Fatalf("upload: %v refreshes=%d", err, refreshes)
		}
	})
	for name, refresh := range map[string]func(*x1cStorage) func(context.Context) error{
		"no refresh": func(*x1cStorage) func(context.Context) error { return nil },
		"refresh failed": func(*x1cStorage) func(context.Context) error {
			return func(context.Context) error { return errors.New("x") }
		},
		"no longer clean": func(s *x1cStorage) func(context.Context) error {
			return func(context.Context) error { observe(s, "ERROR"); return nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := stopped()
			s.refreshUpload = refresh(s)
			writer, err := send(t, s)
			if !errors.Is(err, connectorapi.ErrTransferRefused) || writer.stageCalls != 0 {
				t.Fatalf("upload: %v stages=%d", err, writer.stageCalls)
			}
		})
	}
	for name, states := range map[string][]string{
		"revoked and verified again": {"ERROR", "STOPPED"},
		"left for idle":              {"IDLE"},
		"left for finished and back": {"FINISHED", "STOPPED"},
	} {
		t.Run("during refresh "+name, func(t *testing.T) {
			s := stopped()
			s.refreshUpload = func(context.Context) error {
				for _, state := range states {
					observe(s, state)
				}
				return nil
			}
			writer, err := send(t, s)
			if !errors.Is(err, connectorapi.ErrTransferRefused) || writer.stageCalls != 0 {
				t.Fatalf("upload: %v stages=%d", err, writer.stageCalls)
			}
		})
	}
	for name, change := range map[string]func(*x1cStorage){
		"revoked":     func(s *x1cStorage) { observe(s, "ERROR") },
		"job changed": func(s *x1cStorage) { s.media.invalidate() },
		"idle":        func(s *x1cStorage) { observe(s, "IDLE") },
	} {
		t.Run("during transfer "+name, func(t *testing.T) {
			s := stopped()
			s.refreshUpload = func(context.Context) error { return nil }
			writer := &x1cUploadFakeWriter{files: map[string][]byte{}, stageHook: func(*x1cUploadFakeWriter) { change(s) }}
			tx := newX1CTransfers(s, func(context.Context) (x1cWriter, error) { return writer, nil })
			err := tx.Send(t.Context(), connectorapi.Upload{Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: body}})
			if !errors.Is(err, connectorapi.ErrTransferRefused) || writer.files["/job.gcode.3mf"] != nil {
				t.Fatalf("upload survived: %v", err)
			}
		})
	}
}

func TestX1CRefreshNeedsOKResult(t *testing.T) {
	if x1cRefreshed(connectorapi.Result{OK: true}, nil) != nil {
		t.Fatal("refused an OK refresh")
	}
	if x1cRefreshed(connectorapi.Result{}, nil) == nil || x1cRefreshed(connectorapi.Result{OK: true}, context.Canceled) == nil {
		t.Fatal("accepted an unconfirmed refresh")
	}
}

// The new full report comes from a real session: it verifies STOPPED again, but for another job.
func TestX1CWireStoppedUploadRefusesAnotherJob(t *testing.T) {
	for name, test := range map[string]struct {
		task string
		ok   bool
	}{"same job": {"4004", true}, "another job": {"5005", false}} {
		t.Run(name, func(t *testing.T) {
			p := x1cFake(t, "x1c-finish.synthetic.json")
			p.report = stoppedReport(t, nil)
			d, err := NewX1C(connectorapi.Spec{Config: []byte(`{"read_only_storage":true,"allow_uploads":true,"timeout":"2s"}`)})
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.(*X1CMonitor).Connect(t.Context(), p.endpoint, X1CBaseline())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			waitState(t, s, "STOPPED")
			session, ok := s.(x1cUploadStorageSession)
			if !ok {
				t.Fatalf("session %T cannot upload", s)
			}
			writer := &x1cUploadFakeWriter{files: map[string][]byte{}}
			session.open = func(context.Context) (x1cWriter, error) { return writer, nil }
			p.report = stoppedReport(t, map[string]any{"task_id": test.task})
			err = session.Send(t.Context(), connectorapi.Upload{
				Path: "sdcard/job.gcode.3mf", Content: x1cUploadContent{body: x1cValidUpload(t)},
			})
			if test.ok != (err == nil) || test.ok != (writer.stageCalls == 1) {
				t.Fatalf("upload: %v stages=%d", err, writer.stageCalls)
			}
		})
	}
}

func newStoppedDispatch(t *testing.T) (*dispatchFixture, x1cdispatch.Review) {
	t.Helper()
	f := newDispatchFixture(t, true)
	f.printer.report = stoppedReport(t, nil)
	f.target.StoppedHostJob, f.target.StoppedDeviceJob = "host-job-1", "task:4004"
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	return f, review
}

func TestX1CDispatchStartsAfterStopped(t *testing.T) {
	// Firmware may repeat the canceled job, in a delta or a full report, before it prepares the new one.
	for name, lingering := range map[string]func(*testing.T) []byte{
		"directly": nil,
		"lingering delta": func(*testing.T) []byte {
			return []byte(`{"print":{"command":"push_status","msg":1,"gcode_state":"FAILED"}}`)
		},
		"lingering full report": func(t *testing.T) []byte { return stoppedReport(t, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			f, review := newStoppedDispatch(t)
			var starts atomic.Int32
			f.printer.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
				starts.Add(1)
				var subtask string
				_ = json.Unmarshal(cmd["subtask_name"], &subtask)
				answerControl(f.printer, c, cmd, "success")
				if lingering != nil {
					_ = f.printer.sendTo(c, lingering(t))
				}
				f.printer.report = dispatchReport(t, "RUNNING", "9009", subtask)
				_ = f.printer.sendTo(c, f.printer.report)
			}
			result, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review))
			if err != nil || result.JobID != "task:9009" || starts.Load() != 1 {
				t.Fatalf("start: %+v %v commands=%d", result, err, starts.Load())
			}
		})
	}
}

func TestX1CDispatchStoppedUncertainOutcomes(t *testing.T) {
	for name, fields := range map[string]map[string]any{
		"new job failed":          {"task_id": "9009"},
		"old job alert returned":  {"print_error": 50348044},
		"previous job runs again": {"gcode_state": "RUNNING"},
	} {
		t.Run(name, func(t *testing.T) {
			f, review := newStoppedDispatch(t)
			var starts atomic.Int32
			f.printer.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
				starts.Add(1)
				answerControl(f.printer, c, cmd, "success")
				_ = f.printer.sendTo(c, stoppedReport(t, fields))
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			for range 2 {
				if _, err := f.monitor.Start(ctx, f.target, dispatchStart(review)); !errors.Is(err, x1cdispatch.ErrUncertain) {
					t.Fatalf("start: %v", err)
				}
				ctx = t.Context()
			}
			if starts.Load() != 1 {
				t.Fatalf("published %d starts", starts.Load())
			}
		})
	}
}

// The host's state can lag behind the printer. It may not approve one job while the printer reports another.
func TestX1CDispatchHostAndPrinterMustAgreeOnStoppedJob(t *testing.T) {
	for name, test := range map[string]struct {
		report        map[string]any
		host, printer string
	}{
		"host stopped A, printer stopped B": {map[string]any{"task_id": "5005"}, "host-job-1", "task:4004"},
		"host finished, printer stopped":    {nil, "", ""},
		"host stopped, printer finished":    {map[string]any{"gcode_state": "FINISH"}, "host-job-1", "task:4004"},
		"same number under another id kind": {map[string]any{"subtask_id": "4004"}, "host-job-1", "task:4004"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDispatchFixture(t, true)
			f.printer.report = stoppedReport(t, test.report)
			f.target.StoppedHostJob, f.target.StoppedDeviceJob = test.host, test.printer
			f.connect(t)
			starts := f.startHandler(t, true)
			if _, err := f.monitor.Review(t.Context(), f.target, f.path); err == nil {
				t.Fatal("review accepted a disagreement")
			}
			if starts.Load() != 0 {
				t.Fatalf("published %d starts", starts.Load())
			}
		})
	}
}

func TestX1CDispatchStoppedRefusals(t *testing.T) {
	t.Run("unclean failed cannot be reviewed", func(t *testing.T) {
		for name, fields := range map[string]map[string]any{
			"alert": {"print_error": 50348044}, "heating": {"bed_target_temper": 55}, "missing hms": {"hms": absent{}},
			"missing err": {"err": absent{}}, "no identity": {"task_id": "0"}, "no card": {"sdcard": false},
		} {
			f := newDispatchFixture(t, true)
			f.printer.report = stoppedReport(t, fields)
			f.target.StoppedHostJob, f.target.StoppedDeviceJob = "host-job-1", "task:4004"
			f.connect(t)
			if _, err := f.monitor.Review(t.Context(), f.target, f.path); err == nil {
				t.Errorf("%s reviewed", name)
			}
		}
	})
	for name, change := range map[string]func(*dispatchFixture){
		"host job changed":         func(f *dispatchFixture) { f.target.StoppedHostJob = "host-job-2" },
		"host printer job changed": func(f *dispatchFixture) { f.target.StoppedDeviceJob = "task:5005" },
		"printer job changed": func(f *dispatchFixture) {
			f.printer.report = stoppedReport(t, map[string]any{"task_id": "5005"})
		},
		"alert returned": func(f *dispatchFixture) {
			f.printer.report = stoppedReport(t, map[string]any{"print_error": 50348044})
		},
		"adverse delta without state": func(f *dispatchFixture) {
			a := f.monitor.dispatch.lookup(f.target.Serial)
			f.printer.mu.Lock()
			connections := make([]*fakeConnection, 0, len(f.printer.connections))
			for c := range f.printer.connections {
				connections = append(connections, c)
			}
			f.printer.mu.Unlock()
			_, generation, err := a.s.dispatch.snapshot()
			if err != nil {
				t.Fatal(err)
			}
			f.printer.quiet.Store(true)
			for _, c := range connections {
				_ = f.printer.sendTo(c, []byte(`{"print":{"command":"push_status","msg":1,"nozzle_target_temper":220}}`))
			}
			for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
				if _, current, err := a.s.dispatch.snapshot(); err != nil && current != generation {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("delta did not revoke the evidence")
				}
			}
			if a.storage.media.uploadReady() {
				t.Fatal("delta left the card writable")
			}
			// Even an identical new full report cannot revive the review.
			f.printer.quiet.Store(false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, review := newStoppedDispatch(t)
			starts := f.startHandler(t, true)
			change(f)
			if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); err == nil {
				t.Fatal("stale review started")
			}
			if starts.Load() != 0 {
				t.Fatalf("published %d starts", starts.Load())
			}
		})
	}
}
