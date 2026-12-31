package bambu

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

// X1C firmware keeps gcode_state FAILED after the operator cancels a print and clears the alert. Only a full report
// that positively shows that clean condition is projected as the STOPPED device state. The job itself stays failed:
// /job/state, /job/outcome, /job/id and /bambu/gcode_state are never rewritten. Nothing here infers success or an idle
// printer, says anything about the bed, or sends a printer command.

const (
	x1cStoppedState    = "STOPPED"
	x1cStoppedFirmware = "01.12.01.00" // The only firmware this condition was observed on.
)

// X1CStrongJobID reports whether id names one particular printer job: a task, subtask or start identifier that the
// printer actually set.
func X1CStrongJobID(id string) bool {
	if len(id) > 128 || !utf8.ValidString(id) {
		return false
	}
	kind, value, ok := strings.Cut(id, ":")
	// Reject padded identities so the browser and host bind the exact same job.
	return ok && (kind == "task" || kind == "subtask" || kind == "start") && value == strings.TrimSpace(value) && x1cMeaningful(value)
}

// Report fields that identify the failed job. A delta that changes any of them ends the verification.
var x1cStoppedIdentityKeys = [...]string{"task_id", "subtask_id", "job_id", "gcode_start_time", "subtask_name", "gcode_file"}

// Report fields whose change, like a change of identity, can turn an unverified FAILED into a clean one, so that only a
// new full report can tell.
var x1cStoppedEvidenceKeys = [...]string{
	"gcode_state", "err", "ap_err", "mc_err", "print_error", "mc_print_error_code", "err_code", "errno", "hms",
	"bed_target_temper", "nozzle_target_temper",
}

// x1cStopped belongs to the goroutine that reads the session's reports.
type x1cStopped struct {
	eligible bool
	verified bool
	gcode    string
	identity map[string]string // Raw identity fields of the verifying full report.
	// The evidence last reported by a full report, and last seen at all. A full report that repeats itself does not
	// overwrite what deltas have shown since, so a lasting disagreement between the two asks only once.
	reported, seen map[string]string
}

type x1cStoppedResult struct {
	patches []connectorapi.StatePatch
	// changed means STOPPED now describes another job than it did before.
	changed bool
	// refresh asks for a full report, as a delta alone never verifies.
	refresh bool
}

// project takes one accepted status report with the parser's patches and returns the patches to publish. It never
// modifies the slice it was given.
func (t *x1cStopped) project(frame []byte, patches []connectorapi.StatePatch, full bool) x1cStoppedResult {
	result := x1cStoppedResult{patches: patches}
	if !t.eligible {
		return result
	}
	fields := dispatchFields(frame)
	if raw := fields["gcode_state"]; raw != nil {
		t.gcode = x1cRaw(raw)
	} else if full {
		t.gcode = ""
	}
	moved := t.note(fields, full)
	was := t.verified
	if full {
		previous := t.identity
		t.verified, t.identity = x1cCleanFailed(fields, patches), x1cStoppedIdentity(fields)
		if t.verified {
			result.changed = was && !maps.Equal(previous, t.identity)
			result.patches = x1cWithState(patches, x1cStoppedState)
		}
		return result
	}
	if was && !t.adverse(fields) {
		// A benign delta may repeat FAILED. It keeps, and never renews, the verification.
		if x1cPatch(patches, "/state") != "" {
			result.patches = x1cWithState(patches, x1cStoppedState)
		}
		return result
	}
	if was {
		t.verified = false
		// The delta may carry no gcode_state, so revoke the published state explicitly.
		if x1cPatch(patches, "/state") == "" {
			result.patches = x1cWithState(patches, "ERROR")
		}
	}
	// Only a change asks: repeating what is already known would request full reports for as long as deltas arrive. A
	// delta that still shows a fault or heat cannot have cleared anything.
	result.refresh = moved && t.gcode == "FAILED" && !x1cStoppedDirty(fields)
	return result
}

// note records the evidence of one report and reports whether a delta changed any of it.
func (t *x1cStopped) note(fields dispatchReportFields, full bool) bool {
	if t.seen == nil {
		t.reported, t.seen = make(map[string]string), make(map[string]string)
	}
	moved := false
	for _, key := range slices.Concat(x1cStoppedEvidenceKeys[:], x1cStoppedIdentityKeys[:]) {
		raw := fields[key]
		if raw == nil {
			continue
		}
		value := x1cEvidenceValue(key, raw)
		known := t.seen
		if full {
			known = t.reported
		}
		if previous, ok := known[key]; ok && previous == value {
			continue
		}
		known[key], t.seen[key] = value, value
		moved = moved || !full
	}
	return moved
}

// Track identity exactly as adverse does. For fault and heat fields only a transition to valid evidence can help:
// e.g. bed target 0.0 is equivalent to 0, but the string "0" must not hide a later correction to a number.
func x1cEvidenceValue(key string, raw json.RawMessage) string {
	if key == "gcode_state" || slices.Contains(x1cStoppedIdentityKeys[:], key) {
		return string(raw)
	}
	if x1cStoppedDirty(dispatchReportFields{key: raw}) {
		return "dirty"
	}
	return "clear"
}

// x1cCleanFailed requires explicit evidence in one full report. A missing or null field is never clean. As for every
// dispatch gate, err_code and errno may be absent but must be zero when reported.
func x1cCleanFailed(fields dispatchReportFields, patches []connectorapi.StatePatch) bool {
	return fields != nil && fields.clean(true) && x1cRaw(fields["gcode_state"]) == "FAILED" &&
		string(fields["print_error"]) == "0" &&
		x1cNumericZero(fields["bed_target_temper"]) && x1cNumericZero(fields["nozzle_target_temper"]) &&
		x1cPatch(patches, "/state") == "ERROR" && x1cPatch(patches, connectorapi.JobStatePath) == "ERROR" &&
		x1cPatch(patches, connectorapi.JobOutcomePath) == string(connectorapi.JobFailed) &&
		X1CStrongJobID(x1cPatch(patches, connectorapi.JobIDPath))
}

// x1cStoppedDirty reports whether a delta shows a fault or a heater target.
func x1cStoppedDirty(fields dispatchReportFields) bool {
	if fields == nil || !fields.clean(false) {
		return true
	}
	if raw := fields["print_error"]; raw != nil && string(raw) != "0" {
		return true
	}
	for _, key := range []string{"bed_target_temper", "nozzle_target_temper"} {
		if raw := fields[key]; raw != nil && !x1cNumericZero(raw) {
			return true
		}
	}
	return false
}

// adverse reports whether a delta contradicts the verifying full report.
func (t *x1cStopped) adverse(fields dispatchReportFields) bool {
	if x1cStoppedDirty(fields) || t.gcode != "FAILED" {
		return true
	}
	for _, key := range x1cStoppedIdentityKeys {
		if raw := fields[key]; raw != nil && string(raw) != t.identity[key] {
			return true
		}
	}
	return false
}

// x1cNumericZero accepts only a JSON number equal to zero, never a string, null or an absent field.
func x1cNumericZero(raw json.RawMessage) bool {
	var value *float64
	return json.Unmarshal(raw, &value) == nil && value != nil && *value == 0
}

func x1cStoppedIdentity(fields dispatchReportFields) map[string]string {
	identity := make(map[string]string, len(x1cStoppedIdentityKeys))
	for _, key := range x1cStoppedIdentityKeys {
		if raw := fields[key]; raw != nil {
			identity[key] = string(raw)
		}
	}
	return identity
}

// x1cWithState returns a copy of patches that publishes state at /state.
func x1cWithState(patches []connectorapi.StatePatch, state string) []connectorapi.StatePatch {
	value, _ := json.Marshal(state)
	out := slices.Clone(patches)
	found := false
	for i := range out {
		if out[i].Path == "/state" {
			out[i].Value, found = value, true
		}
	}
	if !found {
		out = append(out, connectorapi.StatePatch{Path: "/state", Value: value})
	}
	return out
}

// requestStoppedRefresh coalesces requests for a full report.
func (s *Session) requestStoppedRefresh() {
	select {
	case s.stoppedRefresh <- struct{}{}:
	default:
	}
}

// watchStoppedEvidence asks for a full report after a delta that may have made a FAILED printer clean, such as the
// operator clearing the alert. It only requests status.
func (s *Session) watchStoppedEvidence() {
	var last time.Time
	for {
		select {
		case <-s.done:
			return
		case <-s.x1cScope.Done():
			return
		case <-s.stoppedRefresh:
		}
		if remaining := time.Second - time.Since(last); remaining > 0 {
			select {
			case <-s.done:
				return
			case <-s.x1cScope.Done():
				return
			case <-time.After(remaining):
			}
		}
		last = time.Now()
		_, _ = s.refresh(s.x1cScope)
	}
}
