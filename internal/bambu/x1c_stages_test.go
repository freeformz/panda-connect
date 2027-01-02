package bambu

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

const stagesPath = "/bambu/stages"

type stagesValue struct {
	JobID     string `json:"job_id"`
	Current   *int   `json:"current"`
	Recent    []int  `json:"recent"`
	Truncated bool   `json:"truncated"`
	Seen      []int  `json:"seen"`
}

func sendStageDelta(t *testing.T, p *fakePrinter, fields string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.connections {
		// An earlier, closed connection may remain; only the live one needs the report.
		_ = p.sendTo(c, []byte(`{"print":{"command":"push_status","msg":1,`+fields+`}}`))
	}
}

// waitStages reads until the published stages value satisfies ok.
func waitStages(t *testing.T, s connectorapi.Session, ok func(stagesValue) bool) stagesValue {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	for {
		select {
		case patch, open := <-s.State():
			if !open {
				t.Fatal("stream ended")
			}
			var value stagesValue
			if patch.Path != stagesPath || string(patch.Value) == "null" {
				continue
			}
			if err := json.Unmarshal(patch.Value, &value); err != nil {
				t.Fatalf("stages %s: %v", patch.Value, err)
			}
			if ok(value) {
				return value
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for stages")
		}
	}
}

func TestX1CMonitorStagesOverWire(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	p.report = changedX1CReport(t, p.report, map[string]any{"stg_cur": 2})
	wire, _, _, _ := startX1CWire(t, NewX1CDriver(time.Second))

	s := connectX1CControl(t, p, wire, X1CBaseline())
	state := readUntil(t, s.State(), "/state")
	var job string
	var value stagesValue
	if json.Unmarshal(state[connectorapi.JobIDPath], &job) != nil || json.Unmarshal(state[stagesPath], &value) != nil ||
		job == "" || value.JobID != job || value.Current == nil || *value.Current != 2 ||
		!slices.Equal(value.Recent, []int{2}) {
		t.Fatalf("initial stages %s for job %s", state[stagesPath], state[connectorapi.JobIDPath])
	}

	// Stages that change faster than the host reads are coalesced to one value that still holds every transition.
	want := []int{2}
	for _, stage := range []int{11, 3, 14, 9, 10, 1, 0} {
		want = append(want, stage)
		sendStageDelta(t, p, `"stg_cur":`+strconv.Itoa(stage))
	}
	got := waitStages(t, s, func(v stagesValue) bool { return v.Current != nil && *v.Current == 0 })
	if !slices.Equal(got.Recent, want) || !slices.Equal(got.Seen, []int{11, 3, 9, 10}) || got.Truncated {
		t.Fatalf("stages = %+v", got)
	}

	sendStageDelta(t, p, `"gcode_state":"FINISH","stg_cur":255`)
	got = waitStages(t, s, func(v stagesValue) bool { return v.Current == nil })
	if got.JobID != job || !slices.Equal(got.Recent, want) {
		t.Fatalf("finished stages = %+v", got)
	}

	// A new connection has observed nothing but its own reports.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = connectX1CControl(t, p, wire, X1CBaseline())
	got = waitStages(t, s, func(stagesValue) bool { return true })
	if !slices.Equal(got.Recent, []int{2}) || len(got.Seen) != 0 {
		t.Fatalf("stages after reconnect = %+v", got)
	}
}

func TestStagesOnlyFromX1CMonitor(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	p.report = changedX1CReport(t, p.report, map[string]any{"stg_cur": 2})
	d := NewDriver(time.Second)
	s, err := d.Connect(t.Context(), p.endpoint, d.Baseline())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if state := readUntil(t, s.State(), "/state"); state[stagesPath] != nil {
		t.Fatalf("shared driver published stages %s", state[stagesPath])
	}
}
