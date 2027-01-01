package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/skaronator/panda-connect/internal/bambu"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
	"github.com/skaronator/panda-connect/internal/x1cupload"
)

const (
	dispatchTimeout   = 90 * time.Second
	dispatchSlots     = 2
	dispatchBodyLimit = 16 << 10
)

type dispatchJobsGetter interface {
	Jobs(context.Context, deviceapi.JobsParams) (deviceapi.Jobs, error)
}

// dispatchRoutes serves the two authenticated, same-origin dispatch calls. The
// dispatcher owns printer-specific preflight and publication; this handler
// owns HTTP, authorization and the host device safety gate.
func dispatchRoutes(devices deviceGetter, access accessChecker, current func() x1cdispatch.Dispatcher,
	thumbnails *thumbnailCache) http.Handler {
	slots := make(chan struct{}, dispatchSlots)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !takeDispatchSlot(slots) {
			writeDispatchStatus(w, http.StatusConflict)
			return
		}
		defer func() { <-slots }()

		ctx, cancel := context.WithTimeout(r.Context(), dispatchTimeout)
		defer cancel()
		body, status := answerDispatch(ctx, r, devices, access, current, thumbnails)
		if status != http.StatusOK {
			writeDispatchStatus(w, status)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
}

func takeDispatchSlot(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func answerDispatch(ctx context.Context, r *http.Request, devices deviceGetter, access accessChecker,
	current func() x1cdispatch.Dispatcher, thumbnails *thumbnailCache) ([]byte, int) {
	deviceID, action, ok := dispatchPath(r.URL.Path)
	if !ok || r.Method != http.MethodPost || r.URL.RawQuery != "" {
		return nil, http.StatusBadRequest
	}
	if !exactHeader(r.Header.Values("Content-Type"), "application/json") ||
		!exactHeader(r.Header.Values("Accept"), "application/json") {
		return nil, http.StatusBadRequest
	}
	principal := routesapi.PrincipalOf(r)
	if !strings.HasPrefix(principal, "user:") || len(principal) == len("user:") {
		return nil, http.StatusForbidden
	}
	if devices == nil || access == nil || current == nil {
		return nil, http.StatusServiceUnavailable
	}

	var request any
	switch action {
	case "review":
		var review struct {
			Path string `json:"path"`
		}
		if !decodeDispatchJSON(r.Body, &review) || !dispatchPathName(review.Path) {
			return nil, http.StatusBadRequest
		}
		request = review.Path
	case "start":
		var start x1cdispatch.Start
		if !decodeDispatchJSON(r.Body, &start) || !validDispatchStart(start) {
			return nil, http.StatusBadRequest
		}
		request = start
	default:
		return nil, http.StatusNotFound
	}

	var confirmed confirmedJob
	target, status := dispatchTarget(ctx, devices, access, principal, deviceID, &confirmed)
	if status != http.StatusOK {
		return nil, status
	}
	dispatcher := current()
	if dispatcher == nil || !target.Recheck(ctx) {
		return nil, http.StatusConflict
	}

	switch action {
	case "review":
		review, err := dispatcher.Review(ctx, target, request.(string))
		if err != nil {
			return nil, dispatchErrorStatus(err)
		}
		body, err := json.Marshal(review)
		if err != nil {
			return nil, http.StatusServiceUnavailable
		}
		return body, http.StatusOK
	case "start":
		result, err := dispatcher.Start(ctx, target, request.(x1cdispatch.Start))
		if err != nil {
			return nil, dispatchErrorStatus(err)
		}
		if result.JobID == "" {
			return nil, http.StatusServiceUnavailable
		}
		thumbnails.confirm(target, confirmed, result)
		body, err := json.Marshal(result)
		if err != nil {
			return nil, http.StatusServiceUnavailable
		}
		return body, http.StatusOK
	default:
		return nil, http.StatusNotFound
	}
}

func dispatchPath(path string) (string, string, bool) {
	rest, ok := strings.CutPrefix(path, "/dispatch/")
	if !ok || strings.Count(rest, "/") != 1 {
		return "", "", false
	}
	id, action, ok := strings.Cut(rest, "/")
	if !ok || !deviceID(id) || (action != "review" && action != "start") {
		return "", "", false
	}
	return id, action, true
}

func exactHeader(values []string, want string) bool {
	return len(values) == 1 && values[0] == want
}

func decodeDispatchJSON(body io.Reader, value any) bool {
	raw, err := io.ReadAll(io.LimitReader(body, dispatchBodyLimit+1))
	if err != nil || len(raw) == 0 || len(raw) > dispatchBodyLimit || !validJSONObject(raw) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return false
	}
	var extra any
	return decoder.Decode(&extra) == io.EOF
}

// validJSONObject checks duplicate names before decoding into a struct. The
// standard decoder rejects unknown names but otherwise silently keeps the last
// duplicate, which is unsafe for an explicit confirmation request.
func validJSONObject(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if !walkDispatchJSON(decoder, 0) {
		return false
	}
	var extra any
	return decoder.Decode(&extra) == io.EOF
}

func walkDispatchJSON(decoder *json.Decoder, depth int) bool {
	if depth > 16 {
		return false
	}
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	if delimiter, ok := token.(json.Delim); ok {
		switch delimiter {
		case '{':
			seen := make(map[string]struct{})
			for decoder.More() {
				keyToken, err := decoder.Token()
				key, ok := keyToken.(string)
				// ASCII only: the decoder also folds some non-ASCII letters onto field names, such as a long s.
				if err != nil || !ok || !lowerASCII(key) {
					return false
				}
				if _, exists := seen[key]; exists {
					return false
				}
				seen[key] = struct{}{}
				if !walkDispatchJSON(decoder, depth+1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim('}')
		case '[':
			for decoder.More() {
				if !walkDispatchJSON(decoder, depth+1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim(']')
		case '}', ']':
			return false
		}
	}
	return true
}

func lowerASCII(key string) bool {
	for _, r := range key {
		if r > unicode.MaxASCII || unicode.IsUpper(r) {
			return false
		}
	}
	return true
}

// confirmedJob is the host's row that Target.ConfirmJob matched: the host's id and the printer's.
type confirmedJob struct{ host, device string }

func dispatchTarget(ctx context.Context, devices deviceGetter, access accessChecker, principal, id string,
	confirmed *confirmedJob) (x1cdispatch.Target, int) {
	decision, err := access.Check(ctx, accessapi.CheckParams{
		Subject: principal, Action: "operate", ObjectType: "device", ObjectID: id,
	})
	if err != nil {
		return x1cdispatch.Target{}, http.StatusServiceUnavailable
	}
	if !decision.Allowed {
		return x1cdispatch.Target{}, http.StatusForbidden
	}
	device, err := devices.Get(ctx, deviceapi.GetParams{Principal: principal, ID: id})
	if errors.Is(err, deviceapi.ErrDenied) {
		return x1cdispatch.Target{}, http.StatusForbidden
	}
	if err != nil {
		return x1cdispatch.Target{}, http.StatusConflict
	}
	if !dispatchDeviceSafe(device, id) {
		return x1cdispatch.Target{}, http.StatusConflict
	}
	jobs, ok := devices.(dispatchJobsGetter)
	if !ok {
		return x1cdispatch.Target{}, http.StatusServiceUnavailable
	}
	preflight, err := jobs.Jobs(ctx, deviceapi.JobsParams{Principal: principal, ID: id})
	if err != nil {
		return x1cdispatch.Target{}, http.StatusConflict
	}
	if preflight.Current != nil {
		return x1cdispatch.Target{}, http.StatusConflict
	}
	stoppedJob, ok := dispatchStoppedJob(device, preflight)
	if !ok {
		return x1cdispatch.Target{}, http.StatusConflict
	}
	target := x1cdispatch.Target{Principal: principal, DeviceID: id, Serial: device.Serial, Epoch: device.CapabilityEpoch,
		StoppedHostJob: stoppedJob}
	if stoppedJob != "" && !decodeStateString(device.State["/job/id"], &target.StoppedDeviceJob) {
		return x1cdispatch.Target{}, http.StatusConflict
	}
	target.ConfirmJob = func(confirm context.Context, jobID string) bool {
		if preflight.Last != nil && preflight.Last.DeviceJobID == jobID {
			return false
		}
		host, ok := dispatchConfirmJob(confirm, jobs, principal, id, jobID)
		if ok {
			*confirmed = confirmedJob{host: host, device: jobID}
		}
		return ok
	}
	target.Recheck = func(check context.Context) bool {
		decision, err := access.Check(check, accessapi.CheckParams{
			Subject: principal, Action: "operate", ObjectType: "device", ObjectID: id,
		})
		if err != nil || !decision.Allowed {
			return false
		}
		latest, err := devices.Get(check, deviceapi.GetParams{Principal: principal, ID: id})
		if err != nil || !sameDispatchDevice(device, latest) {
			return false
		}
		checked, err := jobs.Jobs(check, deviceapi.JobsParams{Principal: principal, ID: id})
		if err != nil || checked.Current != nil {
			return false
		}
		again, ok := dispatchStoppedJob(latest, checked)
		return ok && again == stoppedJob
	}
	return target, http.StatusOK
}

func dispatchDeviceSafe(device deviceapi.Device, id string) bool {
	if device.ID != id || device.Driver != bambu.X1CModuleName || device.Kind != "printer" ||
		device.Vendor != "Bambu Lab" || device.Model != "X1 Carbon" || device.Firmware != "01.12.01.00" ||
		device.Retired || !device.Connected || device.Serial == "" || device.CapabilityEpoch == 0 ||
		!dispatchIssuesSafe(device.Issues) || device.Dialog != nil {
		return false
	}
	var state string
	if !decodeStateString(device.State["/state"], &state) || (state != "IDLE" && state != "FINISHED" && state != "STOPPED") {
		return false
	}
	var enabled bool
	if !decodeStateBool(device.State["/bambu/dispatch_enabled"], &enabled) || !enabled {
		return false
	}
	jobSafe := dispatchJobSafe
	if state == "STOPPED" {
		jobSafe = dispatchStoppedSafe
	}
	return jobSafe(device.State) && dispatchAlertsSafe(device.State, state)
}

// dispatchAlertsSafe requires no print error and no HMS entry. The one exception is the lens notice on its own, for an
// IDLE or FINISHED device whose printer state agrees and whose print_error is explicitly 0. dispatchDeviceSafe has
// already required the verified firmware, and dispatchStoppedSafe still requires an empty list when STOPPED.
func dispatchAlertsSafe(state map[string]json.RawMessage, deviceState string) bool {
	printError, hms := state["/bambu/print_error"], state["/bambu/hms"]
	if !x1cdispatch.LensNoticeOnly(hms) {
		return dispatchEmptyState(printError) && dispatchHMSClear(hms)
	}
	gcode, ok := map[string]string{"IDLE": "IDLE", "FINISHED": "FINISH"}[deviceState]
	return ok && dispatchStateText(state["/bambu/gcode_state"], gcode) && string(bytes.TrimSpace(printError)) == "0"
}

func dispatchHMSClear(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var issues []json.RawMessage
	return json.Unmarshal(raw, &issues) == nil && len(issues) == 0
}

func dispatchIssuesSafe(issues []deviceapi.Issue) bool {
	for _, issue := range issues {
		if issue.Reason != "no_capability_profile" || issue.Severity != "info" {
			return false
		}
	}
	return true
}

func dispatchJobSafe(state map[string]json.RawMessage) bool {
	id := state["/job/id"]
	if dispatchEmptyState(id) {
		return dispatchEmptyState(state["/job/state"]) && dispatchEmptyState(state["/job/outcome"]) &&
			dispatchRunningSafe(state["/job/running"])
	}
	var jobState, outcome, previous string
	if !decodeStateString(id, &previous) || previous == "" || !decodeStateString(state["/job/state"], &jobState) || jobState != "FINISHED" ||
		!decodeStateString(state["/job/outcome"], &outcome) || outcome != "finished" ||
		!dispatchRunningSafe(state["/job/running"]) {
		return false
	}
	return true
}

// dispatchStoppedSafe requires every part of a verified clean FAILED. Unlike the other states, a missing or null value
// is not enough, and the failed job stays failed.
func dispatchStoppedSafe(state map[string]json.RawMessage) bool {
	var id string
	return decodeStateString(state["/job/id"], &id) && bambu.X1CStrongJobID(id) &&
		dispatchStateText(state["/bambu/gcode_state"], "FAILED") && dispatchStateText(state["/job/state"], "ERROR") &&
		dispatchStateText(state["/job/outcome"], "failed") && dispatchRunningSafe(state["/job/running"]) &&
		dispatchStateZero(state["/bambu/print_error"]) && dispatchStateZero(state["/temperature/bed_target"]) &&
		dispatchStateZero(state["/tools/0/nozzle_target_temp"]) &&
		string(bytes.TrimSpace(state["/bambu/hms"])) == "[]" && dispatchAbsent(state["/bambu/control_token"])
}

func dispatchAbsent(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || string(raw) == "null"
}

func dispatchStateText(raw json.RawMessage, want string) bool {
	var got string
	return decodeStateString(raw, &got) && got == want
}

func dispatchStateZero(raw json.RawMessage) bool {
	var value *float64
	return json.Unmarshal(raw, &value) == nil && value != nil && *value == 0
}

// dispatchStoppedJob returns the host's row for the failed job a STOPPED device names, or false. A device in any other
// state needs none, and yields an empty id.
func dispatchStoppedJob(device deviceapi.Device, jobs deviceapi.Jobs) (string, bool) {
	if !dispatchStateText(device.State["/state"], "STOPPED") {
		return "", true
	}
	last := jobs.Last
	if jobs.Current != nil || last == nil || last.ID == "" || !dispatchStateText(device.State["/job/id"], last.DeviceJobID) ||
		(last.State != "ERROR" && last.State != "STOPPED") || last.Outcome != "failed" ||
		last.Ended == nil || last.Ended.IsZero() {
		return "", false
	}
	return last.ID, true
}

func dispatchRunningSafe(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true
	}
	var running bool
	return json.Unmarshal(raw, &running) == nil && !running
}

func sameDispatchDevice(want, got deviceapi.Device) bool {
	if !dispatchDeviceSafe(got, want.ID) || got.Serial != want.Serial || got.CapabilityEpoch != want.CapabilityEpoch {
		return false
	}
	// STOPPED never carries over from or to another state or job.
	if !dispatchStateText(want.State["/state"], "STOPPED") && !dispatchStateText(got.State["/state"], "STOPPED") {
		return true
	}
	var id string
	return decodeStateString(want.State["/job/id"], &id) && dispatchStateText(got.State["/job/id"], id) &&
		dispatchStateText(want.State["/state"], "STOPPED") && dispatchStateText(got.State["/state"], "STOPPED")
}

func decodeStateString(raw json.RawMessage, value *string) bool {
	if len(raw) == 0 {
		return false
	}
	return json.Unmarshal(raw, value) == nil
}

func decodeStateBool(raw json.RawMessage, value *bool) bool {
	if len(raw) == 0 {
		return false
	}
	return json.Unmarshal(raw, value) == nil
}

func dispatchEmptyState(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return true
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text == ""
	}
	return bytes.Equal(raw, []byte("0"))
}

func validDispatchStart(start x1cdispatch.Start) bool {
	if !validLowerHex(start.Token, 32) || !validLowerHex(start.SHA256, 64) || start.Plate < 1 || start.Confirm != "start" ||
		len(start.Selections) == 0 || len(start.Selections) > 8 || start.Options == nil {
		return false
	}
	seen := make(map[int]struct{}, len(start.Selections))
	for _, selection := range start.Selections {
		if selection.ID < 1 || selection.ID > 8 || selection.Source == "" || !validDispatchSource(selection.Source) {
			return false
		}
		if _, exists := seen[selection.ID]; exists {
			return false
		}
		seen[selection.ID] = struct{}{}
	}
	return true
}

func validLowerHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && value == strings.ToLower(value)
}

func validDispatchSource(source string) bool {
	if source == "external" {
		return true
	}
	return len(source) == 2 && (source[0] == 'A' || source[0] == 'B') && source[1] >= '1' && source[1] <= '4'
}

func dispatchPathName(path string) bool {
	name, ok := strings.CutPrefix(path, "/sdcard/")
	return ok && x1cupload.ValidName(name)
}

// dispatchConfirmJob waits for the host to show jobID printing, and returns the host's id for that row.
func dispatchConfirmJob(ctx context.Context, jobs dispatchJobsGetter, principal, id, jobID string) (string, bool) {
	if jobID == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	for {
		answer, err := jobs.Jobs(ctx, deviceapi.JobsParams{Principal: principal, ID: id})
		if err == nil && answer.Current != nil {
			job := answer.Current
			if job.ID != "" && job.DeviceJobID == jobID && job.State == "PRINTING" && job.Outcome == "" && job.Ended == nil {
				return job.ID, true
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", false
		}
		timer := time.NewTimer(min(2*time.Second, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false
		case <-timer.C:
		}
	}
}

func dispatchErrorStatus(err error) int {
	if errors.Is(err, x1cdispatch.ErrUncertain) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return http.StatusServiceUnavailable
	}
	return http.StatusConflict
}

func writeDispatchStatus(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
}
