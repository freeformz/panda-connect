package bambu

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

func x1cControlCapabilities() connectorapi.Set {
	set := connectorapi.Set{}
	for _, verb := range []connectorapi.Capability{VerbPausePrint, VerbResumePrint, VerbStopPrint} {
		set[verb] = connectorapi.Value{Flag: true}
		set[connectorapi.ArgumentKey(verb, "job_id")] = connectorapi.Value{
			Flag: true, Kind: connectorapi.KindString, Required: true, HasLimit: true, Limit: 128,
		}
		set[connectorapi.ArgumentKey(verb, "token")] = connectorapi.Value{
			Flag: true, Kind: connectorapi.KindString, Required: true, HasLimit: true, Limit: 32,
		}
	}
	set[connectorapi.ArgumentKey(VerbStopPrint, "confirm")] = connectorapi.Value{
		Flag: true, Kind: connectorapi.KindString, Required: true, Supported: []string{"stop"}, HasLimit: true, Limit: 4,
	}
	return set
}

func x1cControlsEligible(
	allow bool, firmware connectorapi.FirmwareLabel, address string, options map[string]string, profile connectorapi.Set,
) bool {
	if !allow || firmware.String() != "01.12.01.00" || !x1cPrivateIPv4(address) || options["tls_fingerprint"] == "" {
		return false
	}
	for key := range x1cControlCapabilities() {
		if !profile.Has(key) {
			return false
		}
	}
	return true
}

func newControlToken() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(raw[:])
}

func validControlToken(token string) bool {
	if len(token) != 32 {
		return false
	}
	for i := range token {
		if !((token[i] >= '0' && token[i] <= '9') || (token[i] >= 'a' && token[i] <= 'f')) {
			return false
		}
	}
	return true
}

const controlLifetime = 2 * time.Minute

func (s *Session) x1cControl(ctx context.Context, cmd connectorapi.Command) (connectorapi.Result, error) {
	ctx, cancel := s.storageContext(ctx, s.timeout)
	defer cancel()
	stop := context.AfterFunc(s.x1cScope, cancel)
	defer stop()
	select {
	case s.controlLock <- struct{}{}:
		defer func() { <-s.controlLock }()
	default:
		return connectorapi.Result{}, connectorapi.CommandQueueFull.New("another X1C command is awaiting confirmation")
	}
	// The host can defer delivery while offline. Validate against this session both before and after pushall.
	s.controlMu.Lock()
	valid := s.acceptsControl(ctx, cmd)
	s.controlMu.Unlock()
	if !valid {
		return connectorapi.Result{}, connectorapi.CommandRefusedWithoutReason.New("control or job no longer valid")
	}
	if result, err := s.refresh(ctx); err != nil || !result.OK {
		return connectorapi.Result{}, connectorapi.CommandUnanswered.New("fresh printer state is unavailable")
	}
	p := &pendingControl{answer: make(chan connectorapi.Result, 1), requireFresh: true}
	s.controlMu.Lock()
	if !s.acceptsControl(ctx, cmd) {
		s.controlMu.Unlock()
		return connectorapi.Result{}, connectorapi.CommandRefusedWithoutReason.New("control or job no longer valid")
	}
	switch {
	case cmd.Verb == VerbPausePrint && s.controlState == "PRINTING" && s.controlGcode == "RUNNING":
		p.command, p.expectedState, p.expectedGcode = "pause", "PAUSED", "PAUSE"
	case cmd.Verb == VerbResumePrint && s.controlState == "PAUSED" && s.controlGcode == "PAUSE":
		p.command, p.expectedState, p.expectedGcode = "resume", "PRINTING", "RUNNING"
	case cmd.Verb == VerbStopPrint && cmd.Args["confirm"] == "stop":
		p.command, p.expectedState, p.expectedGcode = "stop", "ERROR", "FAILED"
	default:
		s.controlMu.Unlock()
		return connectorapi.Result{}, connectorapi.CommandRefusedWithoutReason.New("wrong state or missing confirmation")
	}
	p.jobID, p.task, p.subtask, p.start = s.controlJobID, s.controlTask, s.controlSubtask, s.controlStart
	p.sequence = strconv.FormatUint(s.sequence.Add(1), 10)
	frame, _ := json.Marshal(map[string]map[string]string{"print": {"command": p.command, "sequence_id": p.sequence}})
	// Keep the last check, token consumption and publication together. No other report may replace the job
	// in this interval. Firmware still has no atomic job-specific command. Never retry after publication.
	s.controlToken, s.controlTokenAt, s.controlSafe = "", time.Time{}, false
	s.signalControls()
	p.started, s.pendingControl = time.Now(), p
	token := s.client.Publish("device/"+s.serial+"/request", 0, false, frame)
	s.controlMu.Unlock()
	defer func() { s.controlMu.Lock(); s.pendingControl = nil; s.controlMu.Unlock() }()
	if err := awaitToken(ctx, token); err != nil {
		return connectorapi.Result{}, connectorapi.CommandUnanswered.New("command delivery is unconfirmed")
	}
	select {
	case result := <-p.answer:
		if result.FaultCode == connectorapi.CommandUnanswered.Code().String() {
			break
		}
		if s.x1cScope.Err() == nil && s.life.Err() == nil && ctx.Err() == nil {
			return result, nil
		}
	case <-ctx.Done():
	case <-s.done:
	}
	return connectorapi.Result{}, connectorapi.CommandUnanswered.New("printer acceptance is unknown")
}

// Caller holds controlMu. Validate the token independently of the host's descriptor validation.
func (s *Session) acceptsControl(ctx context.Context, cmd connectorapi.Command) bool {
	return s.x1cControlsEligible && s.controlSafe && s.life.Err() == nil && s.x1cScope.Err() == nil && ctx.Err() == nil &&
		time.Since(s.controlTokenAt) < controlLifetime && validControlToken(s.controlToken) &&
		cmd.Args["token"] == s.controlToken && cmd.Args["job_id"] == s.controlJobID
}

func (s *Session) x1cControlReply(frame []byte, at time.Time) {
	var e struct {
		Print struct {
			Command  string          `json:"command"`
			Sequence json.RawMessage `json:"sequence_id"`
			Result   string          `json:"result"`
		} `json:"print"`
	}
	if json.Unmarshal(frame, &e) != nil {
		return
	}
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	p := s.pendingControl
	if p == nil || !p.requireFresh || !at.After(p.started) || e.Print.Command != p.command ||
		strings.Trim(string(e.Print.Sequence), `"`) != p.sequence {
		return
	}
	if strings.EqualFold(e.Print.Result, "success") {
		p.acknowledged = true
		if s.completeControl(p) {
			s.signalControls()
		}
		return
	}
	if strings.EqualFold(e.Print.Result, "fail") || strings.EqualFold(e.Print.Result, "failed") ||
		strings.EqualFold(e.Print.Result, "failure") {
		select {
		case p.answer <- connectorapi.Result{FaultCode: connectorapi.CommandRefusedWithoutReason.Code().String()}:
		default:
		}
	}
}

func x1cMeaningful(v string) bool { return strings.TrimSpace(v) != "" && v != "0" && v != "null" }

// Run under controlMu, whether a successful ACK or a full report is the second observation.
func (s *Session) completeControl(p *pendingControl) bool {
	if !s.x1cCompletionMatches(p) {
		return false
	}
	select {
	case p.answer <- connectorapi.Result{OK: true}:
		p.requireFresh = false
		if s.controlSafe {
			s.controlToken, s.controlTokenAt = newControlToken(), s.controlFullAt
		}
		return true
	default:
		return false
	}
}

func (s *Session) x1cCompletionMatches(p *pendingControl) bool {
	if !s.x1cControlsEligible || p == nil || !p.requireFresh || !p.acknowledged || !s.controlFullAt.After(p.started) ||
		(s.controlAlerts && !(p.command == "stop" && s.controlCancellation)) ||
		s.controlJobID != p.jobID || s.controlTask != p.task || s.controlSubtask != p.subtask || s.controlStart != p.start ||
		!x1cMeaningful(s.controlJobID) ||
		(!x1cMeaningful(s.controlTask) && !x1cMeaningful(s.controlSubtask) && !x1cMeaningful(s.controlStart)) {
		return false
	}
	return s.controlState == p.expectedState && s.controlGcode == p.expectedGcode
}

// A delta may contradict an identity component that is not part of the projected /job/id.
// Preserve the distinction between an absent field and one explicitly cleared by the printer.
func (s *Session) x1cRawEvidence(frame []byte, full bool) (string, string, string, string, bool, bool) {
	var e struct {
		Print struct {
			Gcode        string            `json:"gcode_state"`
			Task         json.RawMessage   `json:"task_id"`
			Subtask      json.RawMessage   `json:"subtask_id"`
			Start        json.RawMessage   `json:"gcode_start_time"`
			Err          json.RawMessage   `json:"err"`
			ApErr        json.RawMessage   `json:"ap_err"`
			McErr        json.RawMessage   `json:"mc_err"`
			PrintError   json.RawMessage   `json:"print_error"`
			McPrintError json.RawMessage   `json:"mc_print_error_code"`
			ErrCode      json.RawMessage   `json:"err_code"`
			Errno        json.RawMessage   `json:"errno"`
			HMS          []json.RawMessage `json:"hms"`
		} `json:"print"`
	}
	if json.Unmarshal(frame, &e) != nil {
		return "", "", "", "", true, false
	}
	raw := func(v json.RawMessage) string {
		var str string
		if json.Unmarshal(v, &str) == nil {
			return str
		}
		x := strings.TrimSpace(string(v))
		if x == "null" || x == "" {
			return ""
		}
		return x
	}
	nz := func(v json.RawMessage) bool {
		x := strings.Trim(strings.TrimSpace(string(v)), `"`)
		return x != "" && x != "0" && x != "null"
	}
	p := e.Print
	task, subtask, start := raw(p.Task), raw(p.Subtask), raw(p.Start)
	if !full {
		if p.Task == nil {
			task = s.controlTask
		}
		if p.Subtask == nil {
			subtask = s.controlSubtask
		}
		if p.Start == nil {
			start = s.controlStart
		}
	}
	otherFaults := len(p.HMS) > 0 || nz(p.Err) || nz(p.ApErr) || nz(p.McErr) || nz(p.McPrintError) ||
		nz(p.ErrCode) || nz(p.Errno)
	alert := otherFaults || nz(p.PrintError)
	cancellation := string(p.PrintError) == "50348044" && p.HMS != nil && !otherFaults // 0x0300400C, JSON numeric only.
	return p.Gcode, task, subtask, start, alert, cancellation
}

func (s *Session) updateX1CControls(frame []byte, patches []connectorapi.StatePatch,
	full bool, at time.Time) []connectorapi.StatePatch {
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	first := !s.controlEnabledSent
	s.controlEnabledSent = true
	if !s.x1cControlsEligible {
		return s.controlPatches(first, first)
	}
	oldToken := s.controlToken
	gcode, task, subtask, start, alert, cancellation := s.x1cRawEvidence(frame, full)
	job, state := x1cPatch(patches, connectorapi.JobIDPath), x1cPatch(patches, "/state")
	newJob := task != s.controlTask || subtask != s.controlSubtask || start != s.controlStart || ((full || job != "") && job != s.controlJobID)
	transition := (full || gcode != "") && gcode != s.controlGcode || (full || state != "") && state != s.controlState
	p := s.pendingControl
	if p != nil && p.requireFresh && at.After(p.started) {
		// A contradictory report permanently invalidates this attempt, even if the old job later reappears.
		unexpected := transition && (gcode != p.expectedGcode || state != p.expectedState)
		// Firmware reports a touchscreen cancel as the task-canceled print error. It is still an
		// alert for preflight and token issuance; only a full, matching stop result may complete it.
		allowedCancellation := full && cancellation && p.command == "stop" && state == "ERROR" && gcode == "FAILED"
		if (alert && !allowedCancellation) || newJob || unexpected {
			p.requireFresh = false
			select {
			case p.answer <- connectorapi.Result{FaultCode: connectorapi.CommandUnanswered.Code().String()}:
			default:
			}
		}
	}
	if newJob || transition || alert {
		s.controlSafe = false
		s.controlToken, s.controlTokenAt = "", time.Time{}
	}
	if !full {
		// Deltas can revoke evidence, never mint a token or prove success. Request a snapshot after a transition.
		if transition || newJob || alert {
			request := transition || newJob || !s.controlAlerts
			s.controlAlerts = true
			if !request {
				return s.controlPatches(first, first || oldToken != s.controlToken)
			}
			select {
			case s.controlRefresh <- struct{}{}:
			default:
			}
		}
		return s.controlPatches(first, first || oldToken != s.controlToken)
	}
	strong := x1cMeaningful(job) && len(job) <= 128 && utf8.ValidString(job) &&
		(x1cMeaningful(task) || x1cMeaningful(subtask) || x1cMeaningful(start))
	s.controlJobID, s.controlTask, s.controlSubtask, s.controlStart = job, task, subtask, start
	s.controlState, s.controlGcode, s.controlFullAt = state, gcode, at
	s.controlAlerts, s.controlCancellation = alert, cancellation
	s.controlSafe = strong && !alert && ((state == "PRINTING" && gcode == "RUNNING") || (state == "PAUSED" && gcode == "PAUSE"))
	if !s.controlSafe {
		s.controlToken, s.controlTokenAt = "", time.Time{}
	}
	if p != nil {
		s.completeControl(p)
	} else if s.controlSafe && (s.controlToken == "" || at.Sub(s.controlTokenAt) >= controlLifetime) {
		s.controlToken, s.controlTokenAt = newControlToken(), at
	}
	return s.controlPatches(first, first || oldToken != s.controlToken)
}

func (s *Session) controlPatches(enabled, token bool) []connectorapi.StatePatch {
	var out []connectorapi.StatePatch
	if enabled {
		b, _ := json.Marshal(s.x1cControlsEligible)
		out = append(out, connectorapi.StatePatch{Path: "/bambu/controls_enabled", Value: b})
	}
	if token {
		b := json.RawMessage("null")
		if s.controlToken != "" {
			b, _ = json.Marshal(s.controlToken)
		}
		out = append(out, connectorapi.StatePatch{Path: "/bambu/control_token", Value: b})
	}
	return out
}

func x1cRaw(v json.RawMessage) string {
	var s string
	if json.Unmarshal(v, &s) == nil {
		return s
	}
	return strings.Trim(strings.TrimSpace(string(v)), `"`)
}
func x1cPatch(ps []connectorapi.StatePatch, path string) string {
	for i := len(ps) - 1; i >= 0; i-- {
		if ps[i].Path == path {
			return x1cRaw(ps[i].Value)
		}
	}
	return ""
}

func (s *Session) retireControls() {
	s.controlMu.Lock()
	if !s.x1cSession {
		s.controlMu.Unlock()
		return
	}
	s.x1cControlsEligible = false
	s.controlSafe = false
	s.controlAlerts = true
	s.controlToken, s.controlTokenAt = "", time.Time{}
	p := s.pendingControl
	s.controlMu.Unlock()
	if p != nil {
		select {
		case p.answer <- connectorapi.Result{FaultCode: connectorapi.CommandUnanswered.Code().String()}:
		default:
		}
	}
	s.signalControls()
}

func (s *Session) signalControls() {
	select {
	case s.controlUpdates <- struct{}{}:
	default:
	}
}

// X1C can send only deltas after a state change. Coalesce snapshot requests and renew expired evidence
// for active jobs. This loop only requests status; it never submits or retries a print command.
func (s *Session) watchControlEvidence() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	var last time.Time
	for {
		select {
		case <-s.done:
			return
		case <-s.x1cScope.Done():
			return
		case <-s.controlRefresh:
		case <-ticker.C:
			s.controlMu.Lock()
			needsRefresh := (s.controlState == "PRINTING" || s.controlState == "PAUSED") && time.Since(s.controlTokenAt) >= controlLifetime
			s.controlMu.Unlock()
			if !needsRefresh {
				continue
			}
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
