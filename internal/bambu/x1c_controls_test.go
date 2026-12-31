package bambu

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
)

func x1cSessionForTest(t *testing.T, p *fakePrinter, allow bool) *Session {
	t.Helper()
	d := NewX1CDriver(time.Second)
	d.allowPrintControls = allow
	s, err := d.Connect(t.Context(), p.endpoint, d.Baseline())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s.(monitorSession).Session.(*Session)
}

func TestX1CControlsRequireEligibilityAndFullArguments(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	s := x1cSessionForTest(t, p, false)
	if s.x1cControlsEligible {
		t.Fatal("controls unexpectedly enabled")
	}
	if caps, _ := s.Capabilities(); caps.Has(VerbPausePrint) {
		t.Fatal("ineligible session advertised pause")
	}
	if _, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint}); !fault.HasCode(err, connectorapi.CapabilityNotSupported.Code()) {
		t.Fatalf("bare X1C pause: %v", err)
	}
}

func TestX1CControlsConsumeTokenAndCorrelateFreshState(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	controls := 0
	p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		controls++
		p.report = []byte(strings.ReplaceAll(string(p.report), `"RUNNING"`, `"PAUSE"`))
		_ = p.sendTo(c, p.report)
		answerControl(p, c, cmd, "success")
	}
	s := x1cSessionForTest(t, p, true)
	caps, _ := s.Capabilities()
	for _, key := range []connectorapi.Capability{
		VerbPausePrint, connectorapi.ArgumentKey(VerbPausePrint, "job_id"), connectorapi.ArgumentKey(VerbPausePrint, "token"),
	} {
		if !caps.Has(key) {
			t.Fatalf("missing capability %s", key)
		}
	}
	state := readUntil(t, s.State(), "/bambu/control_token")
	token := strings.Trim(string(state["/bambu/control_token"]), `"`)
	jobID := strings.Trim(string(state[connectorapi.JobIDPath]), `"`)
	if len(token) != 32 || !validControlToken(token) || jobID == "" || string(state["/bambu/controls_enabled"]) != "true" {
		t.Fatalf("unsafe control state: token=%q job=%q enabled=%s", token, jobID, state["/bambu/controls_enabled"])
	}
	result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: map[string]string{"job_id": jobID, "token": token}})
	if err != nil || !result.OK {
		t.Fatalf("pause: %+v %v", result, err)
	}
	if _, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint, Args: map[string]string{"job_id": jobID, "token": token}}); err == nil {
		t.Fatal("replayed token accepted")
	}
	if controls != 1 {
		t.Fatalf("replay dispatched a print command: controls=%d", controls)
	}
}

func TestX1CStopRequiresCorrelatedFailedReport(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	p.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		p.report = []byte(strings.ReplaceAll(string(p.report), `"RUNNING"`, `"FAILED"`))
		_ = p.sendTo(c, p.report)
		answerControl(p, c, cmd, "success")
	}
	s := x1cSessionForTest(t, p, true)
	state := readUntil(t, s.State(), "/bambu/control_token")
	token := strings.Trim(string(state["/bambu/control_token"]), `"`)
	jobID := strings.Trim(string(state[connectorapi.JobIDPath]), `"`)
	result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbStopPrint, Args: map[string]string{"job_id": jobID, "token": token, "confirm": "stop"}})
	if err != nil || !result.OK {
		t.Fatalf("stop: %+v %v", result, err)
	}
}

func TestX1CControlsRejectBareCoreVerbEvenWhenEligible(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	s := x1cSessionForTest(t, p, true)
	if _, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbPausePrint}); !fault.HasCode(err, connectorapi.ArgumentMissing.Code()) {
		t.Fatalf("bare core pause: %v", err)
	}
}

func TestX1CControlEvidenceLifecycle(t *testing.T) {
	s := &Session{x1cControlsEligible: true}
	now := time.Now()
	frame := []byte(`{"print":{"command":"push_status","msg":0,"task_id":"3","subtask_id":"4","gcode_state":"RUNNING"}}`)
	patches := []connectorapi.StatePatch{
		{Path: connectorapi.JobIDPath, Value: json.RawMessage(`"subtask:4"`)},
		{Path: "/state", Value: json.RawMessage(`"PRINTING"`)},
	}
	s.updateX1CControls(frame, patches, true, now)
	first := s.controlToken
	if !validControlToken(first) {
		t.Fatal("no initial token")
	}
	s.updateX1CControls(frame, patches, true, now.Add(controlLifetime))
	if first == s.controlToken || !validControlToken(s.controlToken) {
		t.Fatal("expired token not rotated")
	}
	// A changed parent task need not affect the normalized subtask ID.
	delta := []byte(`{"print":{"command":"push_status","msg":1,"task_id":"5"}}`)
	s.updateX1CControls(delta, nil, false, now.Add(2*controlLifetime))
	if s.controlToken != "" || s.controlSafe {
		t.Fatal("contradictory raw delta kept token")
	}
	// An identical report arriving between publication and acknowledgement must not re-arm the command.
	s.pendingControl = &pendingControl{command: "pause", started: now, requireFresh: true, answer: make(chan connectorapi.Result, 1)}
	s.updateX1CControls(frame, patches, true, now.Add(3*controlLifetime))
	if s.controlToken != "" {
		t.Fatal("in-flight command rearmed by passive report")
	}
	s.pendingControl = nil
	s.updateX1CControls(frame, patches, true, now.Add(4*controlLifetime))
	if !validControlToken(s.controlToken) {
		t.Fatal("fresh state did not rearm settled command")
	}
}
