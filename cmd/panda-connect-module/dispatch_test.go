package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
}

func (d *dispatchTestDispatcher) Review(context.Context, x1cdispatch.Target, string) (x1cdispatch.Review, error) {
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
