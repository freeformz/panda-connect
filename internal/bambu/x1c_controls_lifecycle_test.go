package bambu

import (
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

func lifecycleWire(t *testing.T) (*fakePrinter, *X1CMonitor, *x1cWireRemote) {
	t.Helper()
	p := x1cFake(t, "x1c-running.synthetic.json")
	d, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(`{"allow_print_controls":true,"timeout":"300ms"}`)})
	if err != nil {
		t.Fatal(err)
	}
	monitor := d.(*X1CMonitor)
	wire, _, _, _ := startX1CWire(t, d.(connectorapi.Outbound))
	return p, monitor, wire
}

func TestX1CControlRawIdentityRotatesWithoutJobIDChange(t *testing.T) {
	cases := []struct {
		name, baseField, baseValue, changedField string
		changedValue                             any
	}{
		{"task", "subtask_id", "5", "task_id", "3003"},
		{"subtask", "subtask_id", "0", "subtask_id", nil},
		{"start", "gcode_start_time", "100", "gcode_start_time", "200"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, wire := x1cControlWire(t, true)
			p.report = changedX1CReport(t, p.report, map[string]any{tc.baseField: tc.baseValue})
			var sent atomic.Int32
			p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
				sent.Add(1)
				answerControl(p, c, cmd, "fail")
			}
			s := connectX1CControl(t, p, wire, X1CBaseline())
			token, job, _ := controlState(t, s)
			p.report = changedX1CReport(t, p.report, map[string]any{tc.changedField: tc.changedValue})
			if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
				t.Fatalf("identity refresh: %+v %v", result, err)
			}
			next, nextJob, _ := controlState(t, s)
			if nextJob != job || next == token {
				t.Fatalf("identity change did not rotate token: (%q,%q) -> (%q,%q)", token, job, next, nextJob)
			}
			if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)}); err == nil || result.OK || sent.Load() != 0 {
				t.Fatalf("old identity token dispatched: %+v %v sends=%d", result, err, sent.Load())
			}
		})
	}
}

func TestX1CControlDeltaRevokesTokenOnContradictionOrAlert(t *testing.T) {
	for _, tc := range []struct {
		name, delta string
	}{
		{"contradiction", `{"print":{"command":"push_status","msg":1,"gcode_state":"PAUSE"}}`},
		{"alert", `{"print":{"command":"push_status","msg":1,"print_error":123}}`},
		{"lens notice", `{"print":{"command":"push_status","msg":1,"hms":` + lensNotice + `}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, wire := x1cControlWire(t, true)
			s := connectX1CControl(t, p, wire, X1CBaseline())
			token, _, _ := controlState(t, s)
			p.report = []byte(tc.delta)
			if _, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err == nil {
				t.Fatal("delta unexpectedly satisfied a full refresh")
			}
			state := readUntil(t, s.State(), "/bambu/control_token")
			if string(state["/bambu/control_token"]) != "null" || token == "" {
				t.Fatalf("delta did not revoke token %q: %s", token, state["/bambu/control_token"])
			}
		})
	}
}

func TestX1CControlPendingInvalidation(t *testing.T) {
	for _, tc := range []string{"alert", "changed job", "normal finish stop"} {
		t.Run(tc, func(t *testing.T) {
			p, wire := x1cControlWire(t, true)
			p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
				if tc == "normal finish stop" {
					p.report = fixture(t, "x1c-finish.synthetic.json")
					_ = p.sendTo(c, p.report)
				} else {
					expected := changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
					_ = p.sendTo(c, expected)
					if tc == "alert" {
						p.report = changedX1CReport(t, expected, map[string]any{"hms": []any{map[string]any{"code": 1}}})
					} else {
						p.report = changedX1CReport(t, expected, map[string]any{"task_id": "3003"})
						_ = p.sendTo(c, p.report)
						p.report = expected
					}
					_ = p.sendTo(c, p.report)
				}
				answerControl(p, c, cmd, "success")
			}
			s := connectX1CControl(t, p, wire, X1CBaseline())
			token, job, _ := controlState(t, s)
			verb, args := VerbPausePrint, x1cControlArgs(job, token)
			if tc == "normal finish stop" {
				verb, args = VerbStopPrint, x1cStopArgs(job, token)
			}
			result, err := s.Do(t.Context(), connectorapi.Command{Verb: verb, Args: args})
			if err == nil || result.OK {
				t.Fatalf("invalidated command succeeded: %+v %v", result, err)
			}
		})
	}
}

func TestX1CControlRetirementLeavesMonitoringAlive(t *testing.T) {
	p, monitor, wire := lifecycleWire(t)
	var sent atomic.Int32
	p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		sent.Add(1)
		answerControl(p, c, cmd, "success")
	}
	s := connectX1CControl(t, p, wire, X1CBaseline())
	token, job, _ := controlState(t, s)
	monitor.RetireCameras()
	if state := readUntil(t, s.State(), "/bambu/controls_enabled"); string(state["/bambu/controls_enabled"]) != "false" {
		t.Fatalf("retired controls remained enabled: %s", state["/bambu/controls_enabled"])
	}
	if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
		t.Fatalf("monitoring did not survive retirement: %+v %v", result, err)
	}
	if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)}); err == nil || result.OK || sent.Load() != 0 {
		t.Fatalf("retired controls dispatched: %+v %v sends=%d", result, err, sent.Load())
	}
}
