package bambu

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
)

// These tests deliberately use the driver RPC boundary and the MQTT fake. They
// are adversarial checks for the X1C control contract, rather than tests of the
// Session's internal fields.
func x1cControlWire(t *testing.T, allow bool) (*fakePrinter, *x1cWireRemote) {
	t.Helper()
	p := x1cFake(t, "x1c-running.synthetic.json")
	raw, _ := json.Marshal(map[string]any{
		"allow_print_controls": allow,
		"timeout":              "300ms",
	})
	d, err := NewX1C(connectorapi.Spec{Config: raw})
	if err != nil {
		t.Fatal(err)
	}
	wire, _, _, _ := startX1CWire(t, d.(connectorapi.Outbound))
	return p, wire
}

func connectX1CControl(t *testing.T, p *fakePrinter, wire *x1cWireRemote, profile connectorapi.Set) connectorapi.Session {
	t.Helper()
	s, err := wire.Connect(t.Context(), p.endpoint, profile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func controlState(t *testing.T, s connectorapi.Session) (token, job string, enabled bool) {
	t.Helper()
	state := readUntil(t, s.State(), "/bambu/control_token")
	_ = json.Unmarshal(state["/bambu/control_token"], &token)
	_ = json.Unmarshal(state[connectorapi.JobIDPath], &job)
	_ = json.Unmarshal(state["/bambu/controls_enabled"], &enabled)
	return token, job, enabled
}

func changedX1CReport(t *testing.T, base []byte, fields map[string]any) []byte {
	t.Helper()
	var envelope map[string]any
	if err := json.Unmarshal(base, &envelope); err != nil {
		t.Fatal(err)
	}
	print, ok := envelope["print"].(map[string]any)
	if !ok {
		t.Fatal("fixture has no print object")
	}
	for key, value := range fields {
		print[key] = value
	}
	result, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func x1cControlArgs(job, token string) map[string]string {
	return map[string]string{"job_id": job, "token": token}
}

func x1cStopArgs(job, token string) map[string]string {
	args := x1cControlArgs(job, token)
	args["confirm"] = "stop"
	return args
}

func TestX1CWireControlGateAndContract(t *testing.T) {
	t.Run("default disabled", func(t *testing.T) {
		p := x1cFake(t, "x1c-running.synthetic.json")
		d, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(`{"timeout":"300ms"}`)})
		if err != nil {
			t.Fatal(err)
		}
		wire, _, _, _ := startX1CWire(t, d.(connectorapi.Outbound))
		s := connectX1CControl(t, p, wire, X1CBaseline())
		state := readUntil(t, s.State(), "/bambu/control_token")
		var enabled bool
		_ = json.Unmarshal(state["/bambu/controls_enabled"], &enabled)
		if enabled || string(state["/bambu/control_token"]) != "null" {
			t.Fatalf("unsafe disabled state: enabled=%s token=%s", state["/bambu/controls_enabled"], state["/bambu/control_token"])
		}
		caps, _ := s.Capabilities()
		if caps.Has(VerbPausePrint) || caps.Has(VerbResumePrint) || caps.Has(VerbStopPrint) {
			t.Fatalf("disabled session advertised controls: %v", caps)
		}
		if _, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint}); !fault.HasCode(err, connectorapi.CapabilityNotSupported.Code()) {
			t.Fatalf("disabled pause: %v", err)
		}
	})

	t.Run("profile must grant every control capability", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		profile := X1CBaseline()
		delete(profile, connectorapi.ArgumentKey(VerbPausePrint, "token"))
		s := connectX1CControl(t, p, wire, profile)
		state := readUntil(t, s.State(), "/bambu/control_token")
		var enabled bool
		_ = json.Unmarshal(state["/bambu/controls_enabled"], &enabled)
		if enabled || string(state["/bambu/control_token"]) != "null" {
			t.Fatalf("unsafe incomplete-profile state: enabled=%s token=%s", state["/bambu/controls_enabled"], state["/bambu/control_token"])
		}
		caps, _ := s.Capabilities()
		if caps.Has(VerbPausePrint) {
			t.Fatal("profile-missing session advertised pause")
		}
	})

	t.Run("eligible capabilities require exact arguments", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, enabled := controlState(t, s)
		if !enabled || !validControlToken(token) || job == "" {
			t.Fatalf("unsafe control state: enabled=%t job=%q token=%q", enabled, job, token)
		}
		caps, _ := s.Capabilities()
		for _, verb := range []connectorapi.Capability{VerbPausePrint, VerbResumePrint, VerbStopPrint} {
			if !caps.Has(verb) {
				t.Fatalf("missing %s", verb)
			}
			for _, arg := range []struct {
				name string
				max  float64
			}{
				{"job_id", 128}, {"token", 32},
			} {
				value, ok := caps[connectorapi.ArgumentKey(verb, arg.name)]
				if !ok || value.Kind != connectorapi.KindString || !value.Required || !value.HasLimit || value.Limit != arg.max {
					t.Fatalf("%s %s capability = %+v", verb, arg.name, value)
				}
			}
		}
		confirm := caps[connectorapi.ArgumentKey(VerbStopPrint, "confirm")]
		if confirm.Kind != connectorapi.KindString || !confirm.Required || !confirm.HasLimit || confirm.Limit != 4 || len(confirm.Supported) != 1 || confirm.Supported[0] != "stop" {
			t.Fatalf("stop confirmation capability = %+v", confirm)
		}
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			answerControl(p, c, cmd, "fail")
		}
		wrongToken := "0" + token[1:]
		if wrongToken == token {
			wrongToken = "1" + token[1:]
		}
		before := dispatched.Load()
		for _, cmd := range []connectorapi.Command{
			{Verb: VerbPausePrint},
			{Verb: VerbStopPrint, Args: x1cControlArgs(job, token)},
			{Verb: VerbStopPrint, Args: x1cStopArgs(job, wrongToken)},
			{Verb: VerbStopPrint, Args: map[string]string{"job_id": job, "token": token, "confirm": "STOP"}},
			{Verb: VerbPausePrint, Args: map[string]string{"job_id": strings.Repeat("j", 129), "token": token}},
			{Verb: VerbPausePrint, Args: map[string]string{"job_id": strings.Repeat("é", 65), "token": token}},
		} {
			if _, err := s.Do(t.Context(), cmd); err == nil {
				t.Fatalf("accepted invalid command %+v", cmd)
			}
		}
		if got := dispatched.Load(); got != before {
			t.Fatalf("validation dispatched a print command: before=%d after=%d", before, got)
		}
	})
}

func TestX1CWireStopEvidenceSafety(t *testing.T) {
	t.Run("bare native stop requires arguments and sends no MQTT", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			answerControl(p, c, cmd, "fail")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		if _, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint}); !fault.HasCode(err, connectorapi.ArgumentMissing.Code()) {
			t.Fatalf("bare native stop: %v", err)
		}
		if dispatched.Load() != 0 {
			t.Fatalf("bare native stop dispatched MQTT: %d", dispatched.Load())
		}
	})

	t.Run("guarded stop succeeds from clean paused state", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "FAILED"})
			_ = p.sendTo(c, p.report)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)})
		if err != nil || !result.OK || dispatched.Load() != 1 {
			t.Fatalf("paused stop: %+v %v dispatches=%d", result, err, dispatched.Load())
		}
	})

	t.Run("HMS PAUSE delta revokes prior token and all controls stay blocked", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		// The PAUSE alert observed on X1C reports print_error 0x07ff8012 alongside HMS.
		p.report = []byte(`{"print":{"command":"push_status","msg":1,"gcode_state":"PAUSE","print_error":134184978,"hms":[{"code":1}]}}`)
		if _, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err == nil {
			t.Fatal("HMS delta unexpectedly satisfied a full refresh")
		}
		state := readUntil(t, s.State(), "/bambu/control_token")
		if string(state["/bambu/control_token"]) != "null" {
			t.Fatalf("HMS PAUSE delta kept token: %s", state["/bambu/control_token"])
		}
		for _, cmd := range []connectorapi.Command{
			{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)},
			{Verb: VerbResumePrint, Args: x1cControlArgs(job, token)},
		} {
			if result, err := s.Do(t.Context(), cmd); err == nil || result.OK {
				t.Fatalf("alert allowed %s: %+v %v", cmd.Verb, result, err)
			}
		}
		if dispatched.Load() != 0 {
			t.Fatalf("alert dispatched controls: %d", dispatched.Load())
		}
	})

	t.Run("operator canceled FAILED report does not authorize controls", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "FAILED", "print_error": 50348044})
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, enabled := controlState(t, s)
		if !enabled || token != "" {
			t.Fatalf("canceled report exposed controls: enabled=%t token=%q", enabled, token)
		}
		for _, cmd := range []connectorapi.Command{
			{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)},
			{Verb: VerbResumePrint, Args: x1cControlArgs(job, token)},
		} {
			if result, err := s.Do(t.Context(), cmd); err == nil || result.OK {
				t.Fatalf("canceled report allowed %s: %+v %v", cmd.Verb, result, err)
			}
		}
		if dispatched.Load() != 0 {
			t.Fatalf("canceled report dispatched controls: %d", dispatched.Load())
		}
	})

	t.Run("confirmed stop may settle on the numeric cancellation evidence", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "FAILED", "print_error": 50348044})
			_ = p.sendTo(c, p.report)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)})
		if err != nil || !result.OK || dispatched.Load() != 1 {
			t.Fatalf("confirmed canceled stop: %+v %v dispatches=%d", result, err, dispatched.Load())
		}
	})

	t.Run("cancellation evidence cannot rescue another failure", func(t *testing.T) {
		cases := []struct {
			name       string
			extra      map[string]any
			wrongState bool
			ack        bool
		}{
			{name: "err", extra: map[string]any{"err": 1}, ack: true},
			{name: "HMS alert", extra: map[string]any{"hms": []any{map[string]any{"code": 1}}}, ack: true},
			{name: "HMS unknown", extra: map[string]any{"hms": nil}, ack: true},
			{name: "lens notice", extra: map[string]any{"hms": json.RawMessage(lensNotice)}, ack: true},
			{name: "string", extra: map[string]any{"print_error": "50348044"}, ack: true},
			{name: "err_code", extra: map[string]any{"err_code": 1}, ack: true},
			{name: "errno", extra: map[string]any{"errno": 1}, ack: true},
			{name: "wrong state first", wrongState: true, ack: true},
			{name: "job mismatch", extra: map[string]any{"task_id": "3003"}, ack: true},
			{name: "missing ACK", ack: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p, wire := x1cControlWire(t, true)
				var dispatched atomic.Int32
				p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
					dispatched.Add(1)
					if tc.wrongState {
						p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "RUNNING", "print_error": 50348044})
						_ = p.sendTo(c, p.report)
					}
					failed := map[string]any{"gcode_state": "FAILED", "print_error": 50348044}
					for key, value := range tc.extra {
						failed[key] = value
					}
					p.report = changedX1CReport(t, p.report, failed)
					_ = p.sendTo(c, p.report)
					if tc.ack {
						answerControl(p, c, cmd, "success")
					}
				}
				s := connectX1CControl(t, p, wire, X1CBaseline())
				token, job, _ := controlState(t, s)
				result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)})
				if err == nil || result.OK || dispatched.Load() != 1 {
					t.Fatalf("unsafe canceled stop: %+v %v dispatches=%d", result, err, dispatched.Load())
				}
			})
		}
	})
}

func TestX1CWireControlHappyPathsAndReplay(t *testing.T) {
	t.Run("resume", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "RUNNING"})
			_ = p.sendTo(c, p.report)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbResumePrint, Args: x1cControlArgs(job, token)})
		if err != nil || !result.OK {
			t.Fatalf("resume: %+v %v", result, err)
		}
	})

	t.Run("stop and replay", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "FAILED"})
			_ = p.sendTo(c, p.report)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)})
		if err != nil || !result.OK || dispatched.Load() != 1 {
			t.Fatalf("stop: %+v %v dispatches=%d", result, err, dispatched.Load())
		}
		result, err = s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)})
		if err == nil || result.OK || dispatched.Load() != 1 {
			t.Fatalf("replayed stop dispatched or succeeded: %+v %v dispatches=%d", result, err, dispatched.Load())
		}
	})
}

func TestX1CWireControlStateAndAcknowledgement(t *testing.T) {
	t.Run("pause success needs the matching transition", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
			_ = p.sendTo(c, p.report)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)})
		if err != nil || !result.OK {
			t.Fatalf("pause: %+v %v", result, err)
		}
	})

	t.Run("confirmation only is insufficient", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) { answerControl(p, c, cmd, "success") }
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)})
		if err == nil || result.OK {
			t.Fatalf("ACK without transition succeeded: %+v %v", result, err)
		}
	})

	t.Run("state only is insufficient", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		p.control = func(c *fakeConnection, _ map[string]json.RawMessage) {
			p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
			_ = p.sendTo(c, p.report)
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)})
		if err == nil || result.OK {
			t.Fatalf("transition without ACK succeeded: %+v %v", result, err)
		}
	})

	t.Run("negative ACK refuses and wrong ACK cannot settle", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		var mode atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			if mode.Load() == 0 {
				answerControl(p, c, cmd, "fail")
				return
			}
			cmd["sequence_id"] = json.RawMessage(`"wrong"`)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)})
		if err != nil || result.OK || result.FaultCode != connectorapi.CommandRefusedWithoutReason.Code().String() {
			t.Fatalf("negative ACK: %+v %v", result, err)
		}
		mode.Store(1)
		// The first token was consumed. A fresh full report makes a new one.
		p.report = fixture(t, "x1c-running.synthetic.json")
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
			t.Fatalf("refresh after negative ACK: %+v %v", result, err)
		}
		token, job, _ = controlState(t, s)
		result, err = s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)})
		if err == nil || result.OK {
			t.Fatalf("wrong ACK settled command: %+v %v", result, err)
		}
	})
}

func TestX1CWireControlTokenLifecycle(t *testing.T) {
	p, wire := x1cControlWire(t, true)
	var dispatched atomic.Int32
	p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		dispatched.Add(1)
		answerControl(p, c, cmd, "fail")
	}
	s1 := connectX1CControl(t, p, wire, X1CBaseline())
	token1, job1, _ := controlState(t, s1)
	if !validControlToken(token1) {
		t.Fatal("initial token is not valid")
	}

	// Passive snapshots preserve a token, but a changed job/state creates a new one.
	p.report = changedX1CReport(t, p.report, map[string]any{"nozzle_temper": 247})
	if result, err := s1.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
		t.Fatalf("passive refresh: %+v %v", result, err)
	}
	passive := readUntil(t, s1.State(), "/tools/0/nozzle_temp")
	if tokenPassive, ok := passive["/bambu/control_token"]; ok {
		var got string
		_ = json.Unmarshal(tokenPassive, &got)
		if got != token1 {
			t.Fatalf("passive report rotated token: %q -> %q", token1, got)
		}
	}

	p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
	if result, err := s1.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
		t.Fatalf("state-change refresh: %+v %v", result, err)
	}
	tokenState, jobState, _ := controlState(t, s1)
	if tokenState == token1 || jobState != job1 || !validControlToken(tokenState) {
		t.Fatalf("state change did not rotate token: old=(%q,%q) new=(%q,%q)", token1, job1, tokenState, jobState)
	}
	p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "RUNNING"})
	if result, err := s1.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
		t.Fatalf("state restore refresh: %+v %v", result, err)
	}
	tokenRunning, _, _ := controlState(t, s1)
	if tokenRunning == tokenState || !validControlToken(tokenRunning) {
		t.Fatalf("state restore did not rotate token: %q -> %q", tokenState, tokenRunning)
	}

	p.report = changedX1CReport(t, p.report, map[string]any{"task_id": "3003"})
	if result, err := s1.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
		t.Fatalf("job-change refresh: %+v %v", result, err)
	}
	token2, job2, _ := controlState(t, s1)
	if token2 == token1 || job2 == job1 || !validControlToken(token2) {
		t.Fatalf("job change did not rotate token: old=(%q,%q) new=(%q,%q)", token1, job1, token2, job2)
	}
	before := dispatched.Load()
	result, err := s1.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job2, token1)})
	if err == nil || result.OK || dispatched.Load() != before {
		t.Fatalf("stale token dispatched: %+v %v calls=%d", result, err, dispatched.Load())
	}

	// Session retirement invalidates its token, and reconnecting mints a new one.
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := wire.Connect(t.Context(), p.endpoint, X1CBaseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	token3, job3, enabled := controlState(t, s2)
	if !enabled || job3 != job2 || token3 == token2 || !validControlToken(token3) {
		t.Fatalf("reconnect reused token or lost eligibility: (%q,%q,%t)", token3, job3, enabled)
	}
	before = dispatched.Load()
	result, err = s2.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job3, token2)})
	if err == nil || result.OK || dispatched.Load() != before {
		t.Fatalf("reconnect accepted retired token: %+v %v calls=%d", result, err, dispatched.Load())
	}

	p.disconnect()
	select {
	case _, open := <-s2.State():
		if open {
			// Drain until the wire session retires; the next iteration checks close.
			for open {
				_, open = <-s2.State()
			}
		}
	case <-time.After(time.Second):
		t.Fatal("disconnect did not retire the session")
	}
	before = dispatched.Load()
	result, err = s2.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job3, token3)})
	if err == nil || result.OK || dispatched.Load() != before {
		t.Fatalf("disconnected session dispatched: %+v %v calls=%d", result, err, dispatched.Load())
	}
}

func TestX1CWireControlStateGatesAndBusy(t *testing.T) {
	t.Run("state refusal does not consume the token", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
			_ = p.sendTo(c, p.report)
			answerControl(p, c, cmd, "success")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbResumePrint, Args: x1cControlArgs(job, token)})
		if !fault.HasCode(err, connectorapi.CommandRefusedWithoutReason.Code()) || result.OK || dispatched.Load() != 0 {
			t.Fatalf("wrong-direction command dispatched: %+v %v calls=%d", result, err, dispatched.Load())
		}
		result, err = s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)})
		if err != nil || !result.OK || dispatched.Load() != 1 {
			t.Fatalf("state refusal consumed usable token: %+v %v calls=%d", result, err, dispatched.Load())
		}
	})

	t.Run("wrong gcode, paused direction, and finished stop are denied", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			answerControl(p, c, cmd, "fail")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		before := dispatched.Load()
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbResumePrint, Args: x1cControlArgs(job, token)}); !fault.HasCode(err, connectorapi.CommandRefusedWithoutReason.Code()) || result.OK || dispatched.Load() != before {
			t.Fatalf("resume while running dispatched: %+v %v", result, err)
		}

		p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
			t.Fatalf("paused refresh: %+v %v", result, err)
		}
		token, job, _ = controlState(t, s)
		before = dispatched.Load()
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)}); !fault.HasCode(err, connectorapi.CommandRefusedWithoutReason.Code()) || result.OK || dispatched.Load() != before {
			t.Fatalf("pause while paused dispatched: %+v %v", result, err)
		}

		p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "RUNNING"})
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
			t.Fatalf("running refresh: %+v %v", result, err)
		}
		token, job, _ = controlState(t, s)
		p.report = fixture(t, "x1c-finish.synthetic.json")
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
			t.Fatalf("finish refresh: %+v %v", result, err)
		}
		before = dispatched.Load()
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)}); err == nil || result.OK || dispatched.Load() != before {
			t.Fatalf("stop after normal finish dispatched: %+v %v", result, err)
		}
	})

	t.Run("state and gcode must agree", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		var dispatched atomic.Int32
		p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
			dispatched.Add(1)
			answerControl(p, c, cmd, "fail")
		}
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		p.report = changedX1CReport(t, p.report, map[string]any{"gcode_state": "PAUSE"})
		// The report is PAUSED at the vendor layer, while the test asks with the old
		// RUNNING token. The refresh must revoke it before any dispatch.
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)}); err == nil || result.OK || dispatched.Load() != 0 {
			t.Fatalf("state/gcode mismatch dispatched: %+v %v calls=%d", result, err, dispatched.Load())
		}
	})

	t.Run("only one control may be in flight", func(t *testing.T) {
		p, wire := x1cControlWire(t, true)
		received := make(chan struct{}, 1)
		p.control = func(_ *fakeConnection, _ map[string]json.RawMessage) { received <- struct{}{} }
		s := connectX1CControl(t, p, wire, X1CBaseline())
		token, job, _ := controlState(t, s)
		firstDone := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			_, err := s.Do(ctx, connectorapi.Command{Verb: VerbPausePrint, Args: x1cControlArgs(job, token)})
			firstDone <- err
		}()
		select {
		case <-received:
		case <-time.After(time.Second):
			t.Fatal("control was not sent")
		}
		result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: x1cStopArgs(job, token)})
		if !fault.HasCode(err, connectorapi.CommandQueueFull.Code()) || result.OK {
			t.Fatalf("second control was not busy: %+v %v", result, err)
		}
		cancel()
		select {
		case <-firstDone:
		case <-time.After(time.Second):
			t.Fatal("first control did not retire")
		}
	})
}
