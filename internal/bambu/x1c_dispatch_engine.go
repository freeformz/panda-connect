package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

const x1cDispatchEvidenceLifetime = 20 * time.Second

var errX1CDispatchUnsafe = errors.New("printer is not in a safe dispatch state")

// Keep the evidence gate, sequence allocation and one QoS 0 publish under the same lock. Never hold
// the lock across FTPS, host RPC, disk access or an MQTT wait. The session owns exactly one engine.
type x1cDispatchEngine struct {
	mu         sync.Mutex
	generation uint64
	fullAt     time.Time
	safe       bool
	evidence   map[string]string
	inventory  x1cdispatch.Inventory
	pending    *x1cDispatchPending
}

type x1cDispatchPending struct {
	started                                time.Time
	sequence, expectedSubtask, previousJob string
	ack, previousStopped                   bool
	jobID                                  string
	done                                   chan struct{}
	closed, failed                         bool
}

func (e *x1cDispatchEngine) fresh() bool {
	age := time.Since(e.fullAt)
	return e.safe && age >= 0 && age < x1cDispatchEvidenceLifetime
}

func (e *x1cDispatchEngine) snapshot() (x1cdispatch.Inventory, uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.fresh() {
		return x1cdispatch.Inventory{}, e.generation, errX1CDispatchUnsafe
	}
	inv := e.inventory
	inv.Sources = slices.Clone(inv.Sources)
	return inv, e.generation, nil
}

// matchesStopped requires the host and this evidence generation to agree on whether the printer is STOPPED, and on
// which job. A host that lags behind the printer must not approve a start over another job.
func (e *x1cDispatchEngine) matchesStopped(generation uint64, hostJob string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	job := ""
	if e.evidence["/state"] == x1cStoppedState {
		job = e.evidence[connectorapi.JobIDPath]
	}
	return e.fresh() && e.generation == generation && job == hostJob
}

type dispatchReportFields map[string]json.RawMessage

func dispatchFields(frame []byte) dispatchReportFields {
	var envelope struct {
		Print dispatchReportFields `json:"print"`
	}
	if json.Unmarshal(frame, &envelope) != nil {
		return nil
	}
	return envelope.Print
}

func (f dispatchReportFields) clean(full bool) bool {
	for _, field := range []string{"err", "ap_err", "mc_err", "print_error", "mc_print_error_code", "err_code", "errno"} {
		raw := f[field]
		if raw == nil && (!full || field == "err_code" || field == "errno") {
			continue
		}
		if string(raw) != "0" && string(raw) != `"0"` {
			return false
		}
	}
	if hms := f["hms"]; full || hms != nil {
		var list []json.RawMessage
		if json.Unmarshal(hms, &list) != nil || list == nil || len(list) != 0 {
			return false
		}
	}
	return true
}

// Deltas can invalidate a full snapshot, never renew one. A partial AMS or virtual-tray update is not
// enough to prove the prior loading still holds. A later full report cannot resurrect an old review.
func (e *x1cDispatchEngine) observe(frame []byte, patches []connectorapi.StatePatch, full bool, at time.Time) {
	fields := dispatchFields(frame)
	evidence := make(map[string]string)
	for _, key := range []string{"sdcard", "gcode_state", "task_id", "subtask_id", "gcode_start_time", "subtask_name", "nozzle_diameter", "ams_status"} {
		if raw := fields[key]; raw != nil {
			evidence[key] = string(raw)
		}
	}
	for _, patch := range patches {
		switch patch.Path {
		case "/state", connectorapi.JobIDPath, connectorapi.JobStatePath, connectorapi.JobOutcomePath:
			evidence[patch.Path] = x1cRaw(patch.Value)
		}
	}
	state, gcode := evidence["/state"], x1cRaw(fields["gcode_state"])
	safe := fields != nil && fields.clean(full) && !at.IsZero()
	var inventory x1cdispatch.Inventory
	if full {
		var err error
		inventory, err = x1cdispatch.ParseInventory(frame)
		job, outcome := evidence[connectorapi.JobStatePath], evidence[connectorapi.JobOutcomePath]
		idle := state == "IDLE" && gcode == "IDLE" && job == "" && evidence[connectorapi.JobIDPath] == ""
		finished := state == "FINISHED" && gcode == "FINISH" && job == "FINISHED" && outcome == "finished"
		// Only x1cStopped publishes STOPPED, and only for a clean FAILED full report. Its job stays failed.
		stopped := state == x1cStoppedState && gcode == "FAILED" && job == "ERROR" && outcome == "failed" &&
			X1CStrongJobID(evidence[connectorapi.JobIDPath])
		safe = safe && err == nil && evidence["sdcard"] == "true" && (idle || finished || stopped)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if full {
		if !safe || !e.safe || !maps.Equal(e.evidence, evidence) || inventory.Revision != e.inventory.Revision {
			e.generation++
		}
		e.safe, e.fullAt, e.inventory, e.evidence = safe, at, inventory, evidence
	} else {
		for key, value := range evidence {
			if e.evidence[key] != value {
				safe = false
			}
		}
		if !safe || fields["ams"] != nil || fields["vt_tray"] != nil {
			e.safe = false
			e.generation++
		}
	}
	if p := e.pending; p != nil && !p.closed && at.After(p.started) {
		p.report(fields, evidence, full)
	}
}

func (p *x1cDispatchPending) settle(failed bool) {
	if failed || (p.ack && p.jobID != "") {
		p.closed, p.failed = true, failed
		close(p.done)
	}
}

// IDLE and preparation can precede the actual run. A delta never proves success. Reject a contrary job,
// missing card, fault, or a regression after matching progress even when the acknowledgement arrives later.
func (p *x1cDispatchPending) report(f dispatchReportFields, evidence map[string]string, full bool) {
	if f == nil || !f.clean(full) || ((full || f["sdcard"] != nil) && evidence["sdcard"] != "true") {
		p.settle(true)
		return
	}
	state, gcode := evidence["/state"], x1cRaw(f["gcode_state"])
	job, name := evidence[connectorapi.JobIDPath], x1cRaw(f["subtask_name"])
	if p.jobID != "" && ((state != "" && state != "PRINTING") || (gcode != "" && gcode != "RUNNING") ||
		(job != "" && job != p.jobID) || (name != "" && name != p.expectedSubtask)) {
		p.settle(true)
		return
	}
	switch gcode {
	case "":
		if full {
			p.settle(true)
		}
	case "IDLE", "PREPARE", "SLICING":
		return
	case "RUNNING":
		if (name != "" && name != p.expectedSubtask) || (job != "" && job == p.previousJob) {
			p.settle(true)
			return
		}
		if !full {
			return
		}
		if state != "PRINTING" || evidence[connectorapi.JobStatePath] != "PRINTING" || name != p.expectedSubtask || !x1cMeaningful(job) {
			p.settle(true)
			return
		}
		p.jobID = job
		p.settle(false)
	case "FAILED":
		// Firmware may still describe the stopped job before it prepares the new one. That is not progress: wait. A full
		// report must still name the previous job, and nothing may fail under another id or the new name.
		if p.previousStopped && p.jobID == "" && name != p.expectedSubtask &&
			(job == p.previousJob || (!full && job == "")) {
			return
		}
		p.settle(true)
	default:
		p.settle(true)
	}
}

// A success acknowledgement alone is never evidence that a print started.
func (e *x1cDispatchEngine) reply(frame []byte, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.pending
	if p == nil || p.closed || !at.After(p.started) {
		return
	}
	f := dispatchFields(frame)
	if x1cRaw(f["command"]) != "project_file" || x1cRaw(f["sequence_id"]) != p.sequence {
		return
	}
	reason := x1cRaw(f["reason"])
	p.ack = strings.EqualFold(x1cRaw(f["result"]), "success") && f.clean(false) &&
		(reason == "" || strings.EqualFold(reason, "success") || reason == "0")
	p.settle(!p.ack)
}

func (e *x1cDispatchEngine) publish(ctx context.Context, s *Session, generation uint64, name string, plate int,
	mapping x1cdispatch.Mapping, options x1cdispatch.Options) (x1cdispatch.Result, error) {
	uncertain := x1cdispatch.ErrUncertain
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	marker := newControlToken()
	if marker == "" {
		return x1cdispatch.Result{}, uncertain
	}
	p := &x1cDispatchPending{sequence: strconv.FormatUint(s.sequence.Add(1), 10), expectedSubtask: "panda-" + marker, done: make(chan struct{})}
	frame, err := x1cProjectFile(name, plate, mapping, options, p.sequence, p.expectedSubtask)
	if err != nil {
		return x1cdispatch.Result{}, err
	}
	e.mu.Lock()
	if e.pending != nil || !e.fresh() || generation == 0 || e.generation != generation || ctx.Err() != nil || s.life.Err() != nil || s.x1cScope.Err() != nil {
		e.mu.Unlock()
		return x1cdispatch.Result{}, errX1CDispatchUnsafe
	}
	p.started, p.previousJob = time.Now(), e.evidence[connectorapi.JobIDPath]
	p.previousStopped = e.evidence["/state"] == x1cStoppedState
	e.pending = p
	token := s.client.Publish("device/"+s.serial+"/request", 0, false, frame)
	e.mu.Unlock()
	defer func() { e.mu.Lock(); e.pending = nil; e.mu.Unlock() }()
	if err := awaitToken(ctx, token); err != nil {
		return x1cdispatch.Result{}, uncertain
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return x1cdispatch.Result{}, uncertain
		case <-s.done:
			return x1cdispatch.Result{}, uncertain
		case <-p.done:
			if p.failed || ctx.Err() != nil || s.life.Err() != nil || s.x1cScope.Err() != nil {
				return x1cdispatch.Result{}, uncertain
			}
			return x1cdispatch.Result{JobID: p.jobID}, nil
		case <-tick.C:
			e.mu.Lock()
			refresh := !p.closed && p.ack && p.jobID == ""
			e.mu.Unlock()
			if refresh {
				// Refresh telemetry, never the print command.
				_, _ = s.refresh(ctx)
			}
		}
	}
}
