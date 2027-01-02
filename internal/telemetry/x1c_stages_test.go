package telemetry

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

type stageRun struct {
	t      *testing.T
	parser *Standard
	// value is the last published stages value, "" before the first.
	value string
}

func newStageRun(t *testing.T) *stageRun {
	options := x1cOptions()
	options.X1CStages = true
	return &stageRun{t: t, parser: NewStandard(options)}
}

// send parses one report and returns the stages value it published, or "" when it published none.
func (r *stageRun) send(message int, fields string) string {
	r.t.Helper()
	frame := `{"print":{"command":"push_status","msg":` + strconv.Itoa(message)
	if fields != "" {
		frame += "," + fields
	}
	patches, _, _, err := r.parser.Parse([]byte(frame + "}}"))
	if err != nil {
		r.t.Fatalf("parse %s: %v", fields, err)
	}
	published := patchValues(patches)["/bambu/stages"]
	if published != "" {
		r.value = published
	}
	return published
}

func (r *stageRun) full(fields string) string  { r.t.Helper(); return r.send(0, fields) }
func (r *stageRun) delta(fields string) string { r.t.Helper(); return r.send(1, fields) }

func (r *stageRun) want(job, current, recent string, truncated bool, seen string) {
	r.t.Helper()
	want := `{"job_id":"` + job + `","current":` + current + `,"recent":[` + recent + `],"truncated":` +
		strconv.FormatBool(truncated) + `,"seen":[` + seen + `]}`
	if r.value != want {
		r.t.Fatalf("stages = %s, want %s", r.value, want)
	}
}

func (r *stageRun) wantNull() {
	r.t.Helper()
	if r.value != "null" {
		r.t.Fatalf("stages = %s, want null", r.value)
	}
}

const stageJobA = `"gcode_state":"RUNNING","task_id":"1","subtask_id":"2","gcode_start_time":"100",` +
	`"subtask_name":"a","gcode_file":"a.gcode"`

func TestX1CStagesTransitions(t *testing.T) {
	r := newStageRun(t)
	r.full(stageJobA)
	r.want("subtask:2", "null", "", false, "")
	r.delta(`"stg_cur":2`)
	r.want("subtask:2", "2", "2", false, "")
	for _, stage := range []string{"11", "3", "14", "3", "9", "10", "0", "254"} {
		r.delta(`"stg_cur":` + stage)
	}
	r.want("subtask:2", "254", "2,11,3,14,3,9,10,0,254", false, "11,3,9,10")

	// Repeats, absent values in deltas and unrelated deltas publish nothing.
	for _, fields := range []string{`"stg_cur":254`, ``, `"mc_percent":3`, `"layer_num":7`, `"stg":[1,2]`,
		`"mc_print_stage":"2"`, `"gcode_state":"RUNNING"`, `"STAGE":1`} {
		if got := r.delta(fields); got != "" {
			t.Fatalf("delta %q published %s", fields, got)
		}
	}
	for range 3 {
		if got := r.full(stageJobA + `,"stg_cur":254`); got == "" {
			t.Fatal("full report did not republish stages")
		}
		r.want("subtask:2", "254", "2,11,3,14,3,9,10,0,254", false, "11,3,9,10")
	}
	// A full report without a stage makes current unknown; the same stage afterwards is not a new transition.
	r.full(stageJobA)
	r.want("subtask:2", "null", "2,11,3,14,3,9,10,0,254", false, "11,3,9,10")
	r.delta(`"stg_cur":254`)
	r.want("subtask:2", "254", "2,11,3,14,3,9,10,0,254", false, "11,3,9,10")
}

func TestX1CStagesTruncationKeepsSeen(t *testing.T) {
	r := newStageRun(t)
	r.full(stageJobA + `,"stg_cur":9`)
	var recent []string
	for i := range 31 {
		stage := strconv.Itoa(20 + i)
		recent = append(recent, stage)
		r.delta(`"stg_cur":` + stage)
	}
	r.want("subtask:2", "50", "9,"+strings.Join(recent, ","), false, "9")
	r.delta(`"stg_cur":3`)
	r.want("subtask:2", "3", strings.Join(recent, ",")+",3", true, "9,3")
	r.delta(`"stg_cur":9`)
	r.want("subtask:2", "9", strings.Join(recent[1:], ",")+",3,9", true, "9,3")

	var summary x1cStageSummary
	if err := json.Unmarshal([]byte(r.value), &summary); err != nil || len(summary.Recent) != 32 {
		t.Fatalf("recent holds %d stages, %v", len(summary.Recent), err)
	}
}

func TestX1CStagesMalformed(t *testing.T) {
	for _, raw := range []string{`null`, `255`, `256`, `-1`, `3.0`, `3.5`, `1e1`, `"3"`, `""`, `true`, `[3]`,
		`{"stg_cur":3}`, `99999999999999999999`} {
		t.Run(raw, func(t *testing.T) {
			r := newStageRun(t)
			r.full(stageJobA + `,"stg_cur":3`)
			patches, _, status, err := r.parser.Parse([]byte(
				`{"print":{"command":"push_status","msg":1,"bed_temper":55,"stg_cur":` + raw + `}}`))
			values := patchValues(patches)
			if err != nil || !status || values["/temperature/bed"] != "55" {
				t.Fatalf("malformed stage disturbed other telemetry: %v status=%v err=%v", values, status, err)
			}
			r.value = values["/bambu/stages"]
			r.want("subtask:2", "null", "3", false, "3")
			r.full(stageJobA + `,"stg_cur":` + raw)
			r.want("subtask:2", "null", "3", false, "3")
		})
	}
}

func TestX1CStagesTerminalAndReset(t *testing.T) {
	for _, state := range []string{"FINISH", "FAILED"} {
		t.Run(state, func(t *testing.T) {
			r := newStageRun(t)
			r.full(stageJobA + `,"stg_cur":3`)
			r.delta(`"gcode_state":"PAUSE","stg_cur":6`)
			r.want("subtask:2", "6", "3,6", false, "3")
			r.delta(`"gcode_state":"` + state + `","stg_cur":10`)
			r.want("subtask:2", "null", "3,6", false, "3")
			if got := r.delta(`"stg_cur":9`); got != "" {
				t.Fatalf("ended job recorded a stage: %s", got)
			}
			r.full(strings.Replace(stageJobA, "RUNNING", state, 1) + `,"stg_cur":9`)
			r.want("subtask:2", "null", "3,6", false, "3")

			// The same identifiers running again are another print.
			r.delta(`"gcode_state":"PREPARE"`)
			r.want("subtask:2", "null", "", false, "")
			r.delta(`"stg_cur":1`)
			r.want("subtask:2", "1", "1", false, "")
			r.delta(`"gcode_state":"IDLE","stg_cur":3`)
			r.wantNull()
		})
		t.Run("first seen "+state, func(t *testing.T) {
			r := newStageRun(t)
			r.full(strings.Replace(stageJobA, "RUNNING", state, 1) + `,"stg_cur":3`)
			r.wantNull()
			r.delta(`"gcode_state":"RUNNING","stg_cur":14`)
			r.want("subtask:2", "14", "14", false, "")
		})
	}
	for name, fields := range map[string]string{
		"idle":          `"gcode_state":"IDLE"`,
		"unknown state": `"gcode_state":"SLICING","stg_cur":3`,
		"empty state":   `"gcode_state":"","stg_cur":3`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newStageRun(t)
			r.full(stageJobA + `,"stg_cur":3`)
			r.delta(fields)
			r.wantNull()
			r.delta(`"gcode_state":"RUNNING","task_id":"1","subtask_id":"2"`)
			r.want("subtask:2", "null", "", false, "")
		})
	}
	t.Run("no identity", func(t *testing.T) {
		r := newStageRun(t)
		r.full(`"gcode_state":"RUNNING","task_id":"0","stg_cur":3`)
		r.wantNull()
		r.full(stageJobA + `,"stg_cur":3`)
		r.full(`"gcode_state":"RUNNING","stg_cur":3`)
		r.wantNull()
	})
	t.Run("new connection", func(t *testing.T) {
		r := newStageRun(t)
		r.full(stageJobA + `,"stg_cur":3`)
		r = newStageRun(t)
		if got := r.delta(`"stg_cur":9`); got != "" {
			t.Fatalf("delta before a full report published %s", got)
		}
		r.full(stageJobA + `,"stg_cur":14`)
		r.want("subtask:2", "14", "14", false, "")
	})
}

func TestX1CStagesReusedAndChangedIdentity(t *testing.T) {
	for name, fields := range map[string]string{
		"task":    `"task_id":"7"`,
		"subtask": `"subtask_id":"7"`,
		"start":   `"gcode_start_time":"200"`,
		"name":    `"subtask_name":"b"`,
		"file":    `"gcode_file":"b.gcode"`,
	} {
		t.Run("delta "+name, func(t *testing.T) {
			r := newStageRun(t)
			r.full(stageJobA + `,"stg_cur":3`)
			r.delta(fields)
			var summary x1cStageSummary
			if err := json.Unmarshal([]byte(r.value), &summary); err != nil || summary.Current != nil ||
				len(summary.Recent) != 0 || len(summary.Seen) != 0 {
				t.Fatalf("stages carried across jobs: %s, %v", r.value, err)
			}
			r.delta(`"stg_cur":14`)
			if err := json.Unmarshal([]byte(r.value), &summary); err != nil ||
				!slices.Equal(summary.Recent, []int{14}) || len(summary.Seen) != 0 {
				t.Fatalf("stages carried across jobs: %s, %v", r.value, err)
			}
		})
	}
	t.Run("full with a new start time", func(t *testing.T) {
		r := newStageRun(t)
		r.full(stageJobA + `,"stg_cur":3`)
		r.full(strings.Replace(stageJobA, `"100"`, `"200"`, 1))
		r.want("subtask:2", "null", "", false, "")
	})
	t.Run("start time compared after a report without it", func(t *testing.T) {
		r := newStageRun(t)
		r.full(stageJobA + `,"stg_cur":3`)
		r.full(`"gcode_state":"RUNNING","subtask_id":"2","gcode_start_time":"0"`)
		r.want("subtask:2", "null", "3", false, "3")
		r.full(`"gcode_state":"RUNNING","subtask_id":"2","gcode_start_time":"200","stg_cur":1`)
		r.want("subtask:2", "1", "1", false, "")
	})
	t.Run("identifiers learned late", func(t *testing.T) {
		r := newStageRun(t)
		r.full(`"gcode_state":"PREPARE","subtask_id":"2","gcode_start_time":"0","stg_cur":3`)
		r.delta(`"gcode_state":"RUNNING","gcode_start_time":"100","subtask_name":"a","gcode_file":"a.gcode"`)
		r.want("subtask:2", "3", "3", false, "3")
	})
	t.Run("job id matches the published one", func(t *testing.T) {
		r := newStageRun(t)
		patches, _, _, err := r.parser.Parse([]byte(
			`{"print":{"command":"push_status","msg":0,"gcode_state":"RUNNING","task_id":"<1>"}}`))
		values := patchValues(patches)
		var summary struct {
			JobID string `json:"job_id"`
		}
		var id string
		if err != nil || json.Unmarshal([]byte(values["/bambu/stages"]), &summary) != nil ||
			json.Unmarshal([]byte(values[connectorapi.JobIDPath]), &id) != nil || summary.JobID != id || id != "task:<1>" {
			t.Fatalf("job ids differ: %v, %v", values, err)
		}
	})
}

func TestX1CStagesIgnoreRepliesAndOtherParsers(t *testing.T) {
	r := newStageRun(t)
	r.full(stageJobA + `,"stg_cur":3`)
	for _, frame := range []string{
		`{"print":{"command":"pause","msg":1,"result":"success","stg_cur":9}}`,
		`{"print":{"command":"push_status","msg":1,"result":"success","stg_cur":9}}`,
		`{"print":{"command":"pause","msg":1,"stg_cur":9}}`,
		`{"info":{"command":"get_version","stg_cur":9}}`,
	} {
		patches, _, status, err := r.parser.Parse([]byte(frame))
		if err != nil || status || len(patches) != 0 {
			t.Fatalf("%s: patches=%v status=%v err=%v", frame, patches, status, err)
		}
	}
	r.delta(`"stg_cur":14`)
	r.want("subtask:2", "14", "3,14", false, "3")

	other := &stageRun{t: t, parser: NewStandard(x1cOptions())}
	if got := other.full(stageJobA + `,"stg_cur":3`); got != "" {
		t.Fatalf("parser without X1CStages published %s", got)
	}
}
