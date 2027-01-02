package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	starts    []x1cdispatch.Start
}

func (d *dispatchTestDispatcher) Review(_ context.Context, target x1cdispatch.Target, _ string) (x1cdispatch.Review, error) {
	d.target = target
	return x1cdispatch.Review{Token: "0123456789abcdef0123456789abcdef"}, nil
}

func (d *dispatchTestDispatcher) Start(ctx context.Context, target x1cdispatch.Target, start x1cdispatch.Start) (x1cdispatch.Result, error) {
	d.starts = append(d.starts, start)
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
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true},
		func() x1cdispatch.Dispatcher { return dispatcher }, nil)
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
	}, nil)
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
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true},
		func() x1cdispatch.Dispatcher { return dispatcher }, nil)
	request := dispatchTestRequest(t, http.MethodPost, "/dispatch/123e4567-e89b-42d3-a456-426614174000/start",
		`{"token":"0123456789abcdef0123456789abcdef","sha256":"`+strings.Repeat("0123456789abcdef", 4)+`","plate":1,"selections":[{"id":1,"source":"external"}],"options":{"timelapse":false,"bed_leveling":true,"flow_calibration":false},"confirm":"start"}`)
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
	for _, raw := range []string{`{"path":"first","Path":"second"}`, `{"selections":[{"id":1,"ID":2}]}`, `{"optionſ":{}}`} {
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
		}, nil)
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

// dispatchTestStart posts one otherwise valid start whose members before "confirm" end with the given text.
func dispatchTestStart(t *testing.T, options string) (*dispatchTestDispatcher, int) {
	t.Helper()
	devices := &dispatchTestDevices{device: dispatchTestDevice(), jobs: []deviceapi.Jobs{{}, {}, {Current: &deviceapi.Job{
		ID: "host-job-7", DeviceJobID: "printer-job-7", State: "PRINTING",
	}}}}
	dispatcher := &dispatchTestDispatcher{}
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true},
		func() x1cdispatch.Dispatcher { return dispatcher }, nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, dispatchTestRequest(t, http.MethodPost,
		"/dispatch/123e4567-e89b-42d3-a456-426614174000/start",
		`{"token":"0123456789abcdef0123456789abcdef","sha256":"`+strings.Repeat("0123456789abcdef", 4)+
			`","plate":1,"selections":[{"id":1,"source":"external"}],`+options+`"confirm":"start"}`))
	return dispatcher, recorder.Code
}

func TestDispatchStartPassesEveryOptionCombination(t *testing.T) {
	for bits := range 8 {
		want := x1cdispatch.Options{Timelapse: bits&1 != 0, BedLeveling: bits&2 != 0, FlowCalibration: bits&4 != 0}
		dispatcher, code := dispatchTestStart(t, fmt.Sprintf(`"options":{"timelapse":%t,"bed_leveling":%t,"flow_calibration":%t},`,
			want.Timelapse, want.BedLeveling, want.FlowCalibration))
		if code != http.StatusOK || len(dispatcher.starts) != 1 {
			t.Fatalf("%+v: status %d, starts %d", want, code, len(dispatcher.starts))
		}
		if got := dispatcher.starts[0].Options; got == nil || *got != want {
			t.Errorf("got %+v; want %+v", got, want)
		}
	}
}

func TestDispatchStartRefusesAnyOtherOptions(t *testing.T) {
	const valid = `{"timelapse":false,"bed_leveling":true,"flow_calibration":false}`
	cases := map[string]string{
		"stale browser": ``, "null": `"options":null,`, "empty": `"options":{},`, "array": `"options":[false,true,false],`,
		"boolean": `"options":true,`, "string": `"options":"",`,
		"twice": `"options":` + valid + `,"options":` + valid + `,`, "alias": `"optionſ":` + valid + `,`,
		"second alias": `"options":` + valid + `,"optionſ":` + valid + `,`, "capital": `"Options":` + valid + `,`,
		"raw field": `"options":` + valid + `,"flow_cali":true,`,
	}
	for name, body := range map[string]string{
		"no timelapse":   `"bed_leveling":true,"flow_calibration":false`,
		"no leveling":    `"timelapse":false,"flow_calibration":false`,
		"no flow":        `"timelapse":false,"bed_leveling":true`,
		"extra":          `"timelapse":false,"bed_leveling":true,"flow_calibration":false,"vibration_cali":false`,
		"renamed":        `"timelapse":false,"bed_leveling":true,"flow_cali":false`,
		"null value":     `"timelapse":null,"bed_leveling":true,"flow_calibration":false`,
		"number value":   `"timelapse":false,"bed_leveling":1,"flow_calibration":false`,
		"string value":   `"timelapse":false,"bed_leveling":true,"flow_calibration":"false"`,
		"object value":   `"timelapse":{},"bed_leveling":true,"flow_calibration":false`,
		"duplicate key":  `"timelapse":false,"timelapse":true,"bed_leveling":true,"flow_calibration":false`,
		"capital key":    `"Timelapse":false,"bed_leveling":true,"flow_calibration":false`,
		"non-ASCII key":  `"timelapſe":false,"bed_leveling":true,"flow_calibration":false`,
		"extra same key": `"timelapse":false,"bed_leveling":true,"flow_calibration":false,"timelapse":false`,
	} {
		cases[name] = `"options":{` + body + `},`
	}
	for name, options := range cases {
		dispatcher, code := dispatchTestStart(t, options)
		if code != http.StatusBadRequest || len(dispatcher.starts) != 0 {
			t.Errorf("%s: status %d, starts %d", name, code, len(dispatcher.starts))
		}
	}
}

func TestDispatchFragmentRequiresOptions(t *testing.T) {
	camera, err := cameraFragment()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := dispatchFragment(camera)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := routesapi.ParseFragment(raw); err != nil {
		t.Fatal(err)
	}
	type optionsSchema struct {
		Required             []string                     `json:"required"`
		Properties           map[string]map[string]string `json:"properties"`
		AdditionalProperties any                          `json:"additionalProperties"`
	}
	type content struct {
		Schema struct {
			Required   []string `json:"required"`
			Properties struct {
				Options optionsSchema `json:"options"`
			} `json:"properties"`
		} `json:"schema"`
	}
	var document struct {
		Paths map[string]struct {
			Post struct {
				RequestBody struct {
					Content map[string]content `json:"content"`
				} `json:"requestBody"`
			} `json:"post"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	schema := document.Paths["/dispatch/{device}/start"].Post.RequestBody.Content["application/json"].Schema
	options := schema.Properties.Options
	keys := []string{"timelapse", "bed_leveling", "flow_calibration"}
	if !slices.Contains(schema.Required, "options") || !slices.Equal(options.Required, keys) ||
		len(options.Properties) != len(keys) || options.AdditionalProperties != false {
		t.Fatalf("start schema = %+v", schema)
	}
	for _, key := range keys {
		if options.Properties[key]["type"] != "boolean" {
			t.Errorf("%s is not a boolean", key)
		}
	}
}

func TestDispatchFragmentBedTypeIsOptionalReviewOutput(t *testing.T) {
	camera, err := cameraFragment()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := dispatchFragment(camera)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := routesapi.ParseFragment(raw); err != nil {
		t.Fatal(err)
	}
	var document struct {
		Components struct {
			Schemas struct {
				Review struct {
					Properties struct {
						Slice struct {
							Required             []string `json:"required"`
							AdditionalProperties any      `json:"additionalProperties"`
							Properties           map[string]struct {
								Type        string   `json:"type"`
								Enum        []string `json:"enum"`
								Description string   `json:"description"`
							} `json:"properties"`
						} `json:"slice"`
					} `json:"properties"`
				} `json:"Review"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	slice := document.Components.Schemas.Review.Properties.Slice
	bed := slice.Properties["bed_type"]
	want := []string{"cool_plate", "eng_plate", "hot_plate", "textured_plate", "supertack_plate", "textured_cool_plate",
		"3d_effect_plate"}
	if bed.Type != "string" || !slices.Equal(bed.Enum, want) || bed.Description == "" ||
		slices.Contains(slice.Required, "bed_type") || slice.AdditionalProperties != false {
		t.Fatalf("slice schema = %+v", slice)
	}
	// The review body and the start request never take it.
	if strings.Count(string(raw), `"bed_type"`) != 1 {
		t.Fatalf("bed_type appears outside the review response: %s", raw)
	}
}

func TestDispatchBedTypeIsNotAnInput(t *testing.T) {
	dispatcher, code := dispatchTestStart(t,
		`"bed_type":"textured_plate","options":{"timelapse":false,"bed_leveling":true,"flow_calibration":false},`)
	if code != http.StatusBadRequest || len(dispatcher.starts) != 0 {
		t.Fatalf("status %d, starts %d", code, len(dispatcher.starts))
	}
}

const dispatchTestLensNotice = `[{"attr":201326848,"code":65540}]`

// lensNoticeTestDevice is an otherwise safe device showing only the lens notice.
func lensNoticeTestDevice(state, gcode string) deviceapi.Device {
	device := dispatchTestDevice()
	device.State["/state"] = json.RawMessage(`"` + state + `"`)
	device.State["/bambu/gcode_state"] = json.RawMessage(`"` + gcode + `"`)
	device.State["/bambu/hms"] = json.RawMessage(dispatchTestLensNotice)
	if state == "FINISHED" {
		device.State["/job/id"] = json.RawMessage(`"task:4004"`)
		device.State["/job/state"] = json.RawMessage(`"FINISHED"`)
		device.State["/job/outcome"] = json.RawMessage(`"finished"`)
	}
	return device
}

func TestDispatchHostLensNotice(t *testing.T) {
	for state, gcode := range map[string]string{"IDLE": "IDLE", "FINISHED": "FINISH"} {
		if device := lensNoticeTestDevice(state, gcode); !dispatchDeviceSafe(device, device.ID) {
			t.Fatalf("%s refused the lens notice", state)
		}
		for path, values := range map[string][]string{
			"/bambu/print_error": {"", `null`, `""`, `"0"`, `0.0`, `1`, `50348044`, `false`},
			"/bambu/gcode_state": {"", `null`, `""`, `"FAILED"`, `"RUNNING"`, `"PAUSE"`, `"PREPARE"`},
			"/bambu/hms": {
				`[{"attr":201326848,"code":65540},{"attr":201326848,"code":65540}]`,
				`[{"attr":201326848,"code":65540},{"attr":117534720,"code":131074}]`,
				`[{"attr":201326848,"code":65540,"level":1}]`, `[{"attr":201326848,"code":65540,"code":65540}]`,
				`[{"attr":201326848,"code":"65540"}]`, `[{"attr":201326848,"code":65540.0}]`,
				`[{"attr":117534720,"code":131074}]`,
			},
			"/state": {`"ERROR"`, `"STOPPED"`, `"PRINTING"`, `"PAUSED"`, `"BUSY"`},
		} {
			for _, value := range values {
				device := lensNoticeTestDevice(state, gcode)
				if value == "" {
					delete(device.State, path)
				} else {
					device.State[path] = json.RawMessage(value)
				}
				if dispatchDeviceSafe(device, device.ID) {
					t.Errorf("%s accepted %s=%q", state, path, value)
				}
			}
		}
		for name, mutate := range map[string]func(*deviceapi.Device){
			"firmware": func(d *deviceapi.Device) { d.Firmware = "01.12.02.00" },
			"model":    func(d *deviceapi.Device) { d.Model = "X1E" },
			"issue":    func(d *deviceapi.Device) { d.Issues = []deviceapi.Issue{{Reason: "jam", Severity: "error"}} },
			"dialog":   func(d *deviceapi.Device) { d.Dialog = &deviceapi.Dialog{} },
		} {
			device := lensNoticeTestDevice(state, gcode)
			mutate(&device)
			if dispatchDeviceSafe(device, device.ID) {
				t.Errorf("%s accepted another %s", state, name)
			}
		}
	}
	stopped := stoppedTestDevice()
	stopped.State["/bambu/hms"] = json.RawMessage(dispatchTestLensNotice)
	if dispatchDeviceSafe(stopped, stopped.ID) {
		t.Error("STOPPED accepted the lens notice")
	}
}

func TestDispatchLensNoticeReviewAndStart(t *testing.T) {
	const base = "/dispatch/123e4567-e89b-42d3-a456-426614174000/"
	confirmed := deviceapi.Jobs{Current: &deviceapi.Job{ID: "host-job-7", DeviceJobID: "printer-job-7", State: "PRINTING"}}
	devices := &dispatchTestDevices{device: lensNoticeTestDevice("IDLE", "IDLE"), jobs: []deviceapi.Jobs{{}, {}, confirmed}}
	dispatcher := &dispatchTestDispatcher{}
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true},
		func() x1cdispatch.Dispatcher { return dispatcher }, nil)
	post := func(action, body string) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, dispatchTestRequest(t, http.MethodPost, base+action, body))
		return recorder.Code
	}
	if code := post("start", `{"token":"0123456789abcdef0123456789abcdef","sha256":"`+strings.Repeat("0123456789abcdef", 4)+
		`","plate":1,"selections":[{"id":1,"source":"external"}],`+
		`"options":{"timelapse":false,"bed_leveling":true,"flow_calibration":false},"confirm":"start"}`); code != http.StatusOK {
		t.Fatalf("start status = %d", code)
	}
	// A real fault beside the notice ends the request's own authority.
	devices.jobs = []deviceapi.Jobs{{}, {}, {}}
	if code := post("review", `{"path":"/sdcard/a.gcode.3mf"}`); code != http.StatusOK || !dispatcher.target.Recheck(t.Context()) {
		t.Fatalf("review status = %d", code)
	}
	devices.device.State["/bambu/print_error"] = json.RawMessage(`50348044`)
	devices.jobs = []deviceapi.Jobs{{}}
	if dispatcher.target.Recheck(t.Context()) {
		t.Fatal("recheck ignored a fault")
	}
}
