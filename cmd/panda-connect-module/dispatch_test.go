package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

type dispatchTestDevices struct {
	device deviceapi.Device
	jobs   []deviceapi.Jobs
}

func (d *dispatchTestDevices) Get(context.Context, deviceapi.GetParams) (deviceapi.Device, error) {
	return d.device, nil
}

func (d *dispatchTestDevices) Jobs(context.Context, deviceapi.JobsParams) (deviceapi.Jobs, error) {
	if len(d.jobs) == 0 {
		return deviceapi.Jobs{}, errors.New("no synthetic jobs answer")
	}
	answer := d.jobs[0]
	d.jobs = d.jobs[1:]
	return answer, nil
}

type dispatchTestAccess struct{ allowed bool }

func (a dispatchTestAccess) Check(context.Context, accessapi.CheckParams) (accessapi.Decision, error) {
	return accessapi.Decision{Allowed: a.allowed}, nil
}

type dispatchTestDispatcher struct {
	confirmed bool
	target    x1cdispatch.Target
}

func (d *dispatchTestDispatcher) Review(_ context.Context, target x1cdispatch.Target, _ string) (x1cdispatch.Review, error) {
	d.target = target
	return x1cdispatch.Review{Token: "0123456789abcdef0123456789abcdef"}, nil
}

func (d *dispatchTestDispatcher) Start(ctx context.Context, target x1cdispatch.Target, _ x1cdispatch.Start) (x1cdispatch.Result, error) {
	d.confirmed = target.ConfirmJob(ctx, "printer-job-7")
	if !d.confirmed {
		return x1cdispatch.Result{}, x1cdispatch.ErrUncertain
	}
	return x1cdispatch.Result{JobID: "printer-job-7"}, nil
}

func dispatchTestDevice() deviceapi.Device {
	return deviceapi.Device{
		Kind: "printer", ID: "123e4567-e89b-42d3-a456-426614174000", Vendor: "Bambu Lab", Model: "X1 Carbon",
		Driver: "panda-connect", Firmware: "01.12.01.00", Serial: "synthetic", Connected: true, CapabilityEpoch: 3,
		Issues: []deviceapi.Issue{{Reason: "no_capability_profile", Severity: "info"}}, State: map[string]json.RawMessage{
			"/state":                  json.RawMessage(`"IDLE"`),
			"/bambu/dispatch_enabled": json.RawMessage(`true`),
			"/job/id":                 json.RawMessage(`null`),
			"/job/state":              json.RawMessage(`null`),
			"/job/outcome":            json.RawMessage(`null`),
			"/bambu/hms":              json.RawMessage(`[]`),
			"/bambu/print_error":      json.RawMessage(`0`),
		},
	}
}

func dispatchTestRequest(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	request, err := (routesapi.Request{
		Method: method, Path: path, Principal: "user:test", Body: []byte(body),
		Headers: map[string][]string{"Content-Type": {"application/json"}, "Accept": {"application/json"}},
	}).HTTP(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestDispatchReviewStrictJSONAndAuthorization(t *testing.T) {
	devices := &dispatchTestDevices{device: dispatchTestDevice(), jobs: []deviceapi.Jobs{{}, {}}}
	dispatcher := &dispatchTestDispatcher{}
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true}, func() x1cdispatch.Dispatcher { return dispatcher })
	request := dispatchTestRequest(t, http.MethodPost, "/dispatch/123e4567-e89b-42d3-a456-426614174000/review",
		`{"path":"/sdcard/plate (1).gcode.3mf"}`)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("review status = %d, want 200", recorder.Code)
	}

	request = dispatchTestRequest(t, http.MethodPost, "/dispatch/123e4567-e89b-42d3-a456-426614174000/review",
		`{"path":"/sdcard/a.gcode.3mf","path":"/sdcard/b.gcode.3mf"}`)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("duplicate review status = %d, want 400", recorder.Code)
	}
}

func TestDispatchRejectsUnsafeInformationalIssue(t *testing.T) {
	device := dispatchTestDevice()
	device.Issues = []deviceapi.Issue{{Reason: "jam", Severity: "error"}}
	devices := &dispatchTestDevices{device: device, jobs: []deviceapi.Jobs{{}}}
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true}, func() x1cdispatch.Dispatcher {
		return &dispatchTestDispatcher{}
	})
	request := dispatchTestRequest(t, http.MethodPost, "/dispatch/123e4567-e89b-42d3-a456-426614174000/review",
		`{"path":"/sdcard/a.gcode.3mf"}`)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("unsafe issue status = %d, want 409", recorder.Code)
	}
}

func TestDispatchStartConfirmsNewHostJob(t *testing.T) {
	devices := &dispatchTestDevices{device: dispatchTestDevice(), jobs: []deviceapi.Jobs{{}, {}, {Current: &deviceapi.Job{
		ID: "host-job-7", DeviceJobID: "printer-job-7", State: "PRINTING",
	}}}}
	dispatcher := &dispatchTestDispatcher{}
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true}, func() x1cdispatch.Dispatcher { return dispatcher })
	request := dispatchTestRequest(t, http.MethodPost, "/dispatch/123e4567-e89b-42d3-a456-426614174000/start",
		`{"token":"0123456789abcdef0123456789abcdef","sha256":"`+strings.Repeat("0123456789abcdef", 4)+`","plate":1,"selections":[{"id":1,"source":"external"}],"confirm":"start"}`)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !dispatcher.confirmed {
		t.Fatalf("start status = %d, confirmed = %t", recorder.Code, dispatcher.confirmed)
	}
}

func TestDispatchHostProjection(t *testing.T) {
	device := dispatchTestDevice()
	for _, tc := range []struct {
		hms string
		ok  bool
	}{{"[]", true}, {"null", true}, {"false", false}, {"0", false}, {"[{}]", false}, {"{}", false}} {
		device.State["/bambu/hms"] = json.RawMessage(tc.hms)
		if dispatchDeviceSafe(device, device.ID) != tc.ok {
			t.Errorf("HMS %s eligibility", tc.hms)
		}
	}
	for _, raw := range []string{`{"path":"first","Path":"second"}`, `{"selections":[{"id":1,"ID":2}]}`} {
		if validJSONObject([]byte(raw)) {
			t.Fatal("accepted conflicting aliases")
		}
	}
}

func stoppedTestDevice() deviceapi.Device {
	device := dispatchTestDevice()
	for path, value := range map[string]string{
		"/state": `"STOPPED"`, "/job/id": `"task:4004"`, "/job/state": `"ERROR"`, "/job/outcome": `"failed"`,
		"/bambu/gcode_state": `"FAILED"`, "/bambu/print_error": `0`, "/bambu/hms": `[]`,
		"/temperature/bed_target": `0`, "/tools/0/nozzle_target_temp": `0`,
	} {
		device.State[path] = json.RawMessage(value)
	}
	return device
}

func stoppedTestJobs() deviceapi.Jobs {
	ended := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return deviceapi.Jobs{Last: &deviceapi.Job{
		ID: "host-job-1", DeviceJobID: "task:4004", State: "ERROR", Outcome: "failed", Ended: &ended,
	}}
}

func TestDispatchStoppedDeviceNeedsEveryPart(t *testing.T) {
	if device := stoppedTestDevice(); !dispatchDeviceSafe(device, device.ID) {
		t.Fatal("clean STOPPED refused")
	}
	for _, path := range []string{"/job/id", "/job/state", "/job/outcome", "/bambu/gcode_state", "/bambu/print_error",
		"/bambu/hms", "/temperature/bed_target", "/tools/0/nozzle_target_temp"} {
		for _, value := range []string{"", "null"} {
			device := stoppedTestDevice()
			if value == "" {
				delete(device.State, path)
			} else {
				device.State[path] = json.RawMessage(value)
			}
			if dispatchDeviceSafe(device, device.ID) {
				t.Errorf("accepted %s=%q", path, value)
			}
		}
	}
	for path, values := range map[string][]string{
		"/job/id":                     {`"task:0"`, `"4004"`, `""`},
		"/job/state":                  {`"STOPPED"`, `"FINISHED"`},
		"/job/outcome":                {`"finished"`, `"cancelled"`},
		"/job/running":                {`true`},
		"/bambu/gcode_state":          {`"FINISH"`, `"RUNNING"`},
		"/bambu/print_error":          {`"0"`, `50348044`},
		"/bambu/hms":                  {`[{}]`},
		"/temperature/bed_target":     {`55`, `"0"`},
		"/tools/0/nozzle_target_temp": {`220`, `"0"`},
		"/state":                      {`"ERROR"`},
		"/bambu/control_token":        {`"0123456789abcdef0123456789abcdef"`, `""`, `0`},
	} {
		for _, value := range values {
			device := stoppedTestDevice()
			device.State[path] = json.RawMessage(value)
			if dispatchDeviceSafe(device, device.ID) {
				t.Errorf("accepted %s=%s", path, value)
			}
		}
	}
	nullToken := stoppedTestDevice()
	nullToken.State["/bambu/control_token"] = json.RawMessage(`null`)
	if !dispatchDeviceSafe(nullToken, nullToken.ID) {
		t.Error("refused a null control token")
	}
	device := stoppedTestDevice()
	device.Dialog = &deviceapi.Dialog{}
	if dispatchDeviceSafe(device, device.ID) {
		t.Error("accepted a dialog")
	}
}

func TestDispatchStoppedRequiresMatchingHostJob(t *testing.T) {
	dispatcher := &dispatchTestDispatcher{}
	review := func(jobs ...deviceapi.Jobs) int {
		devices := &dispatchTestDevices{device: stoppedTestDevice(), jobs: jobs}
		handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true}, func() x1cdispatch.Dispatcher {
			return dispatcher
		})
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, dispatchTestRequest(t, http.MethodPost,
			"/dispatch/123e4567-e89b-42d3-a456-426614174000/review", `{"path":"/sdcard/a.gcode.3mf"}`))
		return recorder.Code
	}
	if code := review(stoppedTestJobs(), stoppedTestJobs()); code != http.StatusOK {
		t.Fatalf("matching job: %d", code)
	}
	if got := dispatcher.target; got.StoppedHostJob != "host-job-1" || got.StoppedDeviceJob != "task:4004" {
		t.Fatalf("target = %q %q", got.StoppedHostJob, got.StoppedDeviceJob)
	}
	stoppedRow := stoppedTestJobs()
	stoppedRow.Last.State = "STOPPED"
	if code := review(stoppedRow, stoppedRow); code != http.StatusOK {
		t.Fatalf("STOPPED row: %d", code)
	}
	for name, change := range map[string]func(*deviceapi.Jobs){
		"no last":       func(j *deviceapi.Jobs) { j.Last = nil },
		"current":       func(j *deviceapi.Jobs) { j.Current = &deviceapi.Job{ID: "x"} },
		"no id":         func(j *deviceapi.Jobs) { j.Last.ID = "" },
		"other job":     func(j *deviceapi.Jobs) { j.Last.DeviceJobID = "task:4005" },
		"subtask alias": func(j *deviceapi.Jobs) { j.Last.DeviceJobID = "subtask:4004" },
		"finished":      func(j *deviceapi.Jobs) { j.Last.State = "FINISHED" },
		"not failed":    func(j *deviceapi.Jobs) { j.Last.Outcome = "cancelled" },
		"no outcome":    func(j *deviceapi.Jobs) { j.Last.Outcome = "" },
		"not ended":     func(j *deviceapi.Jobs) { j.Last.Ended = nil },
		"zero ended":    func(j *deviceapi.Jobs) { j.Last.Ended = &time.Time{} },
	} {
		jobs := stoppedTestJobs()
		change(&jobs)
		if code := review(jobs, jobs); code != http.StatusConflict {
			t.Errorf("%s: %d", name, code)
		}
		// The same change between preflight and the first recheck refuses too.
		if code := review(stoppedTestJobs(), jobs); code != http.StatusConflict {
			t.Errorf("recheck %s: %d", name, code)
		}
	}
	replaced := stoppedTestJobs()
	replaced.Last.ID = "host-job-2"
	if code := review(stoppedTestJobs(), replaced); code != http.StatusConflict {
		t.Errorf("replaced host row: %d", code)
	}
}

func TestDispatchStoppedNeverCarriesAcrossStates(t *testing.T) {
	stopped, idle := stoppedTestDevice(), dispatchTestDevice()
	other := stoppedTestDevice()
	other.State["/job/id"] = json.RawMessage(`"task:5005"`)
	if !sameDispatchDevice(stopped, stoppedTestDevice()) || !sameDispatchDevice(idle, dispatchTestDevice()) {
		t.Fatal("unchanged device refused")
	}
	if sameDispatchDevice(stopped, other) || sameDispatchDevice(stopped, idle) || sameDispatchDevice(idle, stopped) {
		t.Fatal("STOPPED carried across states or jobs")
	}
}
