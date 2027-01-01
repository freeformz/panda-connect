package bambu

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/skaronator/panda-connect/internal/telemetry"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

const lensNotice = `[{"attr":201326848,"code":65540}]`

// noticeReport is a full dispatch report with some print fields replaced by literal JSON. An empty value removes one.
func noticeReport(t *testing.T, state, task, subtask string, fields map[string]string) []byte {
	t.Helper()
	var envelope struct {
		Print map[string]json.RawMessage `json:"print"`
	}
	if err := json.Unmarshal(dispatchReport(t, state, task, subtask), &envelope); err != nil {
		t.Fatal(err)
	}
	all := map[string]string{"hms": lensNotice}
	maps.Copy(all, fields)
	for key, value := range all {
		if value == "" {
			delete(envelope.Print, key)
		} else {
			envelope.Print[key] = json.RawMessage(value)
		}
	}
	result, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func noticeFixture(t *testing.T, state string) *dispatchFixture {
	t.Helper()
	f := newDispatchFixture(t, true)
	task := "4004"
	if state == "IDLE" {
		task = "0"
	}
	f.printer.report = noticeReport(t, state, task, "0", nil)
	f.connect(t)
	return f
}

func TestX1CDispatchLensNoticeReviewStart(t *testing.T) {
	for _, state := range []string{"IDLE", "FINISH"} {
		t.Run(state, func(t *testing.T) {
			f := noticeFixture(t, state)
			review, err := f.monitor.Review(t.Context(), f.target, f.path)
			if err != nil {
				t.Fatal(err)
			}
			var starts atomic.Int32
			f.printer.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
				starts.Add(1)
				var subtask string
				_ = json.Unmarshal(cmd["subtask_name"], &subtask)
				// In-flight deltas: the notice again, with and without its numeric print_error, then cleared.
				for _, delta := range []string{
					`{"print":{"command":"push_status","msg":1,"hms":` + lensNotice + `}}`,
					`{"print":{"command":"push_status","msg":1,"gcode_state":"PREPARE","print_error":0,"hms":` + lensNotice + `}}`,
					`{"print":{"command":"push_status","msg":1,"hms":[]}}`,
				} {
					_ = f.printer.sendTo(c, []byte(delta))
				}
				_ = f.printer.sendTo(c, noticeReport(t, "PREPARE", "9009", subtask, nil))
				reply, _ := json.Marshal(map[string]any{"print": map[string]any{"command": "project_file",
					"sequence_id": cmd["sequence_id"], "result": "success", "print_error": 0,
					"hms": json.RawMessage(lensNotice)}})
				_ = f.printer.sendTo(c, reply)
				f.printer.report = noticeReport(t, "RUNNING", "9009", subtask, nil)
				_ = f.printer.sendTo(c, f.printer.report)
			}
			result, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review))
			if err != nil || result.JobID != "task:9009" || starts.Load() != 1 {
				t.Fatalf("start: %+v %v commands=%d", result, err, starts.Load())
			}
		})
	}
}

func TestX1CDispatchLensNoticeReportsStayStrict(t *testing.T) {
	for name, fields := range map[string]map[string]string{
		"second entry":        {"hms": `[{"attr":201326848,"code":65540},{"attr":117534720,"code":131074}]`},
		"repeated entry":      {"hms": `[{"attr":201326848,"code":65540},{"attr":201326848,"code":65540}]`},
		"extra key":           {"hms": `[{"attr":201326848,"code":65540,"level":1}]`},
		"string code":         {"hms": `[{"attr":201326848,"code":"65540"}]`},
		"fraction":            {"hms": `[{"attr":201326848,"code":65540.0}]`},
		"missing print_error": {"print_error": ""},
		"null print_error":    {"print_error": `null`},
		"string print_error":  {"print_error": `"0"`},
		"print error":         {"print_error": `50348044`},
		"other fault":         {"mc_err": `1`},
		"missing hms":         {"hms": ""},
	} {
		t.Run("review "+name, func(t *testing.T) {
			f := noticeFixture(t, "FINISH")
			f.printer.report = noticeReport(t, "FINISH", "4004", "0", fields)
			if _, err := f.monitor.Review(t.Context(), f.target, f.path); err == nil {
				t.Fatal("reviewed an unsafe report")
			}
		})
		t.Run("receipt "+name, func(t *testing.T) {
			p := &x1cDispatchPending{lensNotice: true, done: make(chan struct{}), expectedSubtask: "panda-x", ack: true}
			evidence := map[string]string{"sdcard": "true", "/state": "PRINTING", "/job/id": "task:9009", "/job/state": "PRINTING"}
			p.report(dispatchFields(noticeReport(t, "RUNNING", "9009", "panda-x", fields)), evidence, true)
			if !p.closed || !p.failed {
				t.Fatal("unsafe receipt was not refused")
			}
		})
	}
}

func TestX1CDispatchLensNoticeReceiptScope(t *testing.T) {
	evidence := map[string]string{"sdcard": "true", "/state": "PRINTING", "/job/id": "task:9009", "/job/state": "PRINTING"}
	receive := func(granted bool, frames ...[]byte) *x1cDispatchPending {
		p := &x1cDispatchPending{lensNotice: granted, done: make(chan struct{}), expectedSubtask: "panda-x", ack: true}
		for _, frame := range frames {
			if !p.closed {
				p.report(dispatchFields(frame), evidence, string(dispatchFields(frame)["msg"]) == "0")
			}
		}
		return p
	}
	running := noticeReport(t, "RUNNING", "9009", "panda-x", nil)
	if p := receive(true, running); !p.closed || p.failed {
		t.Fatal("refused the matching report of a start granted over the notice")
	}
	if p := receive(false, running); !p.failed {
		t.Fatal("a start reviewed without the notice tolerated it")
	}
	for name, delta := range map[string]string{
		"string print_error": `{"print":{"msg":1,"print_error":"0"}}`,
		"string beside":      `{"print":{"msg":1,"print_error":"0","hms":` + lensNotice + `}}`,
		"fault":              `{"print":{"msg":1,"print_error":50348044}}`,
		"other entry":        `{"print":{"msg":1,"hms":[{"attr":117534720,"code":131074}]}}`,
		"null hms":           `{"print":{"msg":1,"hms":null}}`,
	} {
		if p := receive(true, []byte(delta), running); !p.failed {
			t.Errorf("%s did not end the receipt", name)
		}
	}
	// A delta never proves success.
	if p := receive(true, []byte(`{"print":{"msg":1,"gcode_state":"RUNNING","hms":`+lensNotice+`}}`)); p.closed {
		t.Fatal("a delta settled the receipt")
	}
}

func TestX1CDispatchLensNoticeNotGrantedInFlight(t *testing.T) {
	f := newDispatchFixture(t, true)
	f.connect(t)
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.printer.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		var subtask string
		_ = json.Unmarshal(cmd["subtask_name"], &subtask)
		f.printer.report = noticeReport(t, "RUNNING", "9009", subtask, nil)
		answerControl(f.printer, c, cmd, "success")
		_ = f.printer.sendTo(c, f.printer.report)
	}
	if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); !errors.Is(err, x1cdispatch.ErrUncertain) {
		t.Fatalf("start: %v", err)
	}
}

// noticeParser projects next as a session that has just parsed the full report base would.
func noticeParser(t *testing.T, base, next []byte) ([]connectorapi.StatePatch, bool, bool, error) {
	t.Helper()
	parser := telemetry.NewStandard(telemetry.StandardOptions{SingleNozzle: true, X1CAMS: true})
	if _, _, _, err := parser.Parse(base); err != nil {
		t.Fatal(err)
	}
	return parser.Parse(next)
}

func TestX1CDispatchLensNoticeInvalidation(t *testing.T) {
	delta := func(fields string) []byte { return []byte(`{"print":{"command":"push_status","msg":1` + fields + `}}`) }
	full := func(fields map[string]string) []byte { return noticeReport(t, "FINISH", "4004", "0", fields) }
	clear := map[string]string{"hms": `[]`}
	type step struct {
		frame []byte
		full  bool
	}
	for name, test := range map[string]struct {
		reviewed []byte
		steps    []step
		accepted bool
	}{
		"notice repeats": {full(nil), []step{{delta(`,"hms":` + lensNotice), false},
			{delta(`,"print_error":0,"hms":` + lensNotice), false}, {full(nil), true}}, true},
		"notice then fault": {full(nil), []step{{delta(`,"print_error":50348044`), false}, {full(nil), true}}, false},
		"second entry": {full(nil), []step{{delta(`,"hms":[{"attr":201326848,"code":65540},{"code":1}]`), false},
			{full(nil), true}}, false},
		"string print_error": {full(nil), []step{{delta(`,"print_error":"0"`), false}, {full(nil), true}}, false},
		"full fault": {full(nil), []step{{full(map[string]string{"print_error": `50348044`}), true},
			{full(nil), true}}, false},
		"notice cleared": {full(nil), []step{{full(clear), true}}, false},
		"notice appears": {full(clear), []step{{full(nil), true}}, false},
		"notice appears by delta": {full(clear), []step{{delta(`,"hms":` + lensNotice), false},
			{full(clear), true}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDispatchFixture(t, true)
			f.printer.report = test.reviewed
			f.connect(t)
			review, err := f.monitor.Review(t.Context(), f.target, f.path)
			if err != nil {
				t.Fatal(err)
			}
			active := f.monitor.dispatch.lookup(f.target.Serial)
			engine := active.s.dispatch
			_, before, err := engine.snapshot()
			if err != nil {
				t.Fatal(err)
			}
			for _, next := range test.steps {
				// The steps bypass the parser, so a full report repeats the projection of the reviewed one.
				patches, _, _, err := noticeParser(t, f.printer.report, next.frame)
				if err != nil {
					t.Fatal(err)
				}
				engine.observe(next.frame, patches, next.full, time.Now())
				if next.full {
					f.printer.report = next.frame
				}
			}
			_, after, err := engine.snapshot()
			if (err == nil && before == after) != test.accepted {
				t.Fatalf("review generation %d then %d (%v); want accepted=%t", before, after, err, test.accepted)
			}
			if !test.accepted {
				starts := f.startHandler(t, true)
				if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); err == nil || starts.Load() != 0 {
					t.Fatalf("stale review started: %v commands=%d", err, starts.Load())
				}
			}
		})
	}
}

func TestX1CDispatchLensNoticeReply(t *testing.T) {
	for name, test := range map[string]struct {
		granted bool
		fields  string
		ack     bool
	}{
		"no alert fields":      {true, ``, true},
		"notice":               {true, `,"hms":` + lensNotice, true},
		"notice and zero":      {true, `,"print_error":0,"hms":` + lensNotice, true},
		"not granted":          {false, `,"hms":` + lensNotice, false},
		"string print_error":   {true, `,"print_error":"0","hms":` + lensNotice, false},
		"fault":                {true, `,"err_code":1,"hms":` + lensNotice, false},
		"other entry":          {true, `,"hms":[{"attr":117534720,"code":131074}]`, false},
		"two hms lists":        {true, `,"hms":[{"code":1}],"hms":` + lensNotice, false},
		"two spellings of hms": {true, `,"HMS":[{"code":1}],"hms":` + lensNotice, false},
		"two print errors":     {true, `,"print_error":1,"print_error":0,"hms":` + lensNotice, false},
	} {
		started := time.Now()
		p := &x1cDispatchPending{lensNotice: test.granted, sequence: "7", started: started, done: make(chan struct{})}
		engine := &x1cDispatchEngine{pending: p}
		engine.reply([]byte(`{"print":{"command":"project_file","sequence_id":"7","result":"success"`+test.fields+`}}`),
			started.Add(time.Second))
		if p.ack != test.ack || p.failed == test.ack {
			t.Errorf("%s: ack=%t failed=%t", name, p.ack, p.failed)
		}
	}
}

func TestX1CDispatchLensNoticeAmbiguousReports(t *testing.T) {
	report := string(noticeReport(t, "FINISH", "4004", "0", nil))
	for name, extra := range map[string]string{
		"second hms list":    `"hms":[{"code":1}],`,
		"other case hms":     `"HMS":[{"code":1}],`,
		"second print error": `"print_error":50348044,`,
	} {
		t.Run(name, func(t *testing.T) {
			f := noticeFixture(t, "FINISH")
			f.printer.report = []byte(strings.Replace(report, `"print":{`, `"print":{`+extra, 1))
			if _, err := f.monitor.Review(t.Context(), f.target, f.path); err == nil {
				t.Fatal("reviewed an ambiguous report")
			}
		})
	}
}
