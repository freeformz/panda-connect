package telemetry

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
)

// X1C stage history is a record of what this connection observed in stg_cur for one job. It is not proof that a print
// succeeded, nor that a stage missing from it did not happen.

const (
	x1cStagesPath      = "/bambu/stages"
	x1cMaxStageHistory = 32
	x1cStageUnknown    = 255
)

// x1cKeptStages are the stage codes remembered for the whole job, even after recent history drops them.
var x1cKeptStages = [...]int{3, 9, 10, 11}

// x1cStageSummary is the published value. It carries no printer metadata beyond the /job/id string and stage numbers.
type x1cStageSummary struct {
	JobID     string `json:"job_id"`
	Current   *int   `json:"current"`
	Recent    []int  `json:"recent"` // Oldest to newest stage transitions.
	Truncated bool   `json:"truncated"`
	Seen      []int  `json:"seen"` // x1cKeptStages in first seen order.
}

// x1cStageIdentity is the task, subtask, start time, name and file that belong to a job, as far as they are known.
type x1cStageIdentity [5]string

type x1cStageJob struct {
	summary  x1cStageSummary
	identity x1cStageIdentity
	terminal bool
}

// x1cStages tracks the stages of one job at a time. A new connection starts with a new tracker.
type x1cStages struct {
	job       *x1cStageJob
	published []byte
}

// observe applies one accepted status report, with the parser's job id and gcode_state and the report's raw stg_cur.
// It returns the value to publish, and whether to publish it: always for a full report, else only on a change.
func (x *x1cStages) observe(id, state string, identity x1cStageIdentity, stage json.RawMessage,
	full bool) (json.RawMessage, bool) {
	active := state == "PREPARE" || state == "RUNNING" || state == "PAUSE"
	terminal := state == "FINISH" || state == "FAILED"
	// A job that becomes active again after it ended is another print, even when the printer reuses its identifiers.
	if job := x.job; job != nil && (job.summary.JobID != id || !active && !terminal || job.terminal && active ||
		job.conflicts(identity)) {
		x.job = nil
	}
	if x.job == nil && active && id != "" {
		x.job = &x1cStageJob{summary: x1cStageSummary{JobID: id, Recent: []int{}, Seen: []int{}}}
	}
	var summary *x1cStageSummary // A job first seen after it ended has nothing to summarize.
	if job := x.job; job != nil {
		job.learn(identity)
		job.terminal = terminal
		switch {
		case terminal:
			job.summary.Current = nil
		case stage != nil:
			job.record(stage)
		case full:
			job.summary.Current = nil
		}
		summary = &job.summary
	}
	value, _ := json.Marshal(summary) // only a string, integers and a boolean
	changed := full || !bytes.Equal(value, x.published)
	x.published = value
	return value, changed
}

// conflicts reports whether identity names something else than the tracked job. An unreported value says nothing.
func (j *x1cStageJob) conflicts(identity x1cStageIdentity) bool {
	for i, value := range identity {
		if meaningful(value) && meaningful(j.identity[i]) && value != j.identity[i] {
			return true
		}
	}
	return false
}

func (j *x1cStageJob) learn(identity x1cStageIdentity) {
	for i, value := range identity {
		if meaningful(value) {
			j.identity[i] = value
		}
	}
}

// record takes one raw stg_cur. Only an integer JSON number from 0 to 254 is a stage; 255 and anything else make the
// current stage unknown. A stage equal to the last recorded one is not a transition.
func (j *x1cStageJob) record(raw json.RawMessage) {
	number, err := strconv.ParseUint(string(raw), 10, 8)
	if err != nil || number == x1cStageUnknown {
		j.summary.Current = nil
		return
	}
	stage := int(number)
	s := &j.summary
	s.Current = &stage
	if n := len(s.Recent); n > 0 && s.Recent[n-1] == stage {
		return
	}
	s.Recent = append(s.Recent, stage)
	if excess := len(s.Recent) - x1cMaxStageHistory; excess > 0 {
		s.Recent, s.Truncated = slices.Delete(s.Recent, 0, excess), true
	}
	if slices.Contains(x1cKeptStages[:], stage) && !slices.Contains(s.Seen, stage) {
		s.Seen = append(s.Seen, stage)
	}
}
