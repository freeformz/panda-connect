package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

const thumbnailTestID = "123e4567-e89b-42d3-a456-426614174000"

var thumbnailTestPNG = []byte("synthetic image bytes")

type thumbnailTestHost struct {
	device           deviceapi.Device
	jobs             deviceapi.Jobs
	allowed          bool
	checks           []accessapi.CheckParams
	reads            []string // the principals of device and job reads
	checkErr, getErr error
	jobsErr          error
}

func (h *thumbnailTestHost) Get(_ context.Context, params deviceapi.GetParams) (deviceapi.Device, error) {
	h.reads = append(h.reads, params.Principal)
	return h.device, h.getErr
}

func (h *thumbnailTestHost) Jobs(_ context.Context, params deviceapi.JobsParams) (deviceapi.Jobs, error) {
	h.reads = append(h.reads, params.Principal)
	return h.jobs, h.jobsErr
}

func (h *thumbnailTestHost) Check(_ context.Context, params accessapi.CheckParams) (accessapi.Decision, error) {
	h.checks = append(h.checks, params)
	return accessapi.Decision{Allowed: h.allowed}, h.checkErr
}

// printingHost is the host after the cached start: its job is current and the printer busy.
func printingHost() *thumbnailTestHost {
	device := dispatchTestDevice()
	device.State["/state"] = json.RawMessage(`"PRINTING"`)
	return &thumbnailTestHost{device: device, allowed: true, jobs: deviceapi.Jobs{
		Current: &deviceapi.Job{ID: "host-job-7", DeviceJobID: "printer-job-7", State: "PRINTING"},
	}}
}

func thumbnailTestTarget() x1cdispatch.Target {
	return x1cdispatch.Target{Principal: "user:test", DeviceID: thumbnailTestID, Serial: "synthetic", Epoch: 3}
}

func filledThumbnailCache() *thumbnailCache {
	cache := newThumbnailCache()
	cache.confirm(thumbnailTestTarget(), confirmedJob{host: "host-job-7", device: "printer-job-7"},
		x1cdispatch.Result{JobID: "printer-job-7", Thumbnail: thumbnailTestPNG})
	return cache
}

func thumbnailGet(t *testing.T, handler http.Handler, change func(*routesapi.Request)) *httptest.ResponseRecorder {
	t.Helper()
	request := routesapi.Request{Method: http.MethodGet, Path: "/jobs/" + thumbnailTestID + "/thumbnail",
		Principal: "user:test", Headers: map[string][]string{"Accept": {"application/json"}}}
	if change != nil {
		change(&request)
	}
	inner, err := request.HTTP(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, inner)
	if recorder.Header().Get("Cache-Control") != "no-store" ||
		recorder.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("headers = %v", recorder.Header())
	}
	return recorder
}

const thumbnailBase64 = "c3ludGhldGljIGltYWdlIGJ5dGVz" // thumbnailTestPNG

func TestThumbnailCurrentThenLast(t *testing.T) {
	host := printingHost()
	handler := thumbnailRoutes(host, host, filledThumbnailCache())
	want := `{"job_id":"host-job-7","device_job_id":"printer-job-7","current":true,"thumbnail_png":"` +
		thumbnailBase64 + `"}`
	if got := thumbnailGet(t, handler, nil); got.Code != http.StatusOK || got.Body.String() != want {
		t.Fatalf("current: %d %s", got.Code, got.Body)
	}
	if len(host.checks) != 1 || host.checks[0] != (accessapi.CheckParams{
		Subject: "user:test", Action: "operate", ObjectType: "device", ObjectID: thumbnailTestID,
	}) || strings.Join(host.reads, ",") != "user:test,user:test" {
		t.Fatalf("checks %+v reads %v", host.checks, host.reads)
	}
	host.jobs = deviceapi.Jobs{Last: host.jobs.Current}
	want = strings.Replace(want, `"current":true`, `"current":false`, 1)
	if got := thumbnailGet(t, handler, nil); got.Code != http.StatusOK || got.Body.String() != want {
		t.Fatalf("last: %d %s", got.Code, got.Body)
	}
}

func TestThumbnailMisses(t *testing.T) {
	cached := deviceapi.Job{ID: "host-job-7", DeviceJobID: "printer-job-7"}
	for name, change := range map[string]func(*thumbnailTestHost){
		"no jobs": func(h *thumbnailTestHost) { h.jobs = deviceapi.Jobs{} },
		"another current hides the cached last": func(h *thumbnailTestHost) {
			h.jobs = deviceapi.Jobs{Current: &deviceapi.Job{ID: "host-job-8", DeviceJobID: "printer-job-8"}, Last: &cached}
		},
		"reused printer number": func(h *thumbnailTestHost) { h.jobs.Current.ID = "host-job-8" },
		"other printer number":  func(h *thumbnailTestHost) { h.jobs.Current.DeviceJobID = "printer-job-8" },
		"other last host id": func(h *thumbnailTestHost) {
			h.jobs = deviceapi.Jobs{Last: &deviceapi.Job{ID: "host-job-8", DeviceJobID: "printer-job-7"}}
		},
		"other last printer number": func(h *thumbnailTestHost) {
			h.jobs = deviceapi.Jobs{Last: &deviceapi.Job{ID: "host-job-7", DeviceJobID: "printer-job-8"}}
		},
		"disconnected":   func(h *thumbnailTestHost) { h.device.Connected = false },
		"retired":        func(h *thumbnailTestHost) { h.device.Retired = true },
		"other device":   func(h *thumbnailTestHost) { h.device.ID = "other" },
		"other serial":   func(h *thumbnailTestHost) { h.device.Serial = "other" },
		"new epoch":      func(h *thumbnailTestHost) { h.device.CapabilityEpoch++ },
		"other model":    func(h *thumbnailTestHost) { h.device.Model = "X1E" },
		"other firmware": func(h *thumbnailTestHost) { h.device.Firmware = "01.12.02.00" },
		"other driver":   func(h *thumbnailTestHost) { h.device.Driver = "other" },
		"dispatch disabled": func(h *thumbnailTestHost) {
			h.device.State["/bambu/dispatch_enabled"] = json.RawMessage(`false`)
		},
		"dispatch unknown": func(h *thumbnailTestHost) { delete(h.device.State, "/bambu/dispatch_enabled") },
	} {
		host := printingHost()
		change(host)
		got := thumbnailGet(t, thumbnailRoutes(host, host, filledThumbnailCache()), nil)
		if got.Code != http.StatusOK || got.Body.String() != "{}" {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
}

func TestThumbnailIsPrivate(t *testing.T) {
	// Another user who may operate the printer learns nothing, and the host is not read for them.
	host := printingHost()
	handler := thumbnailRoutes(host, host, filledThumbnailCache())
	got := thumbnailGet(t, handler, func(r *routesapi.Request) { r.Principal = "user:other" })
	if got.Code != http.StatusOK || got.Body.String() != "{}" || len(host.reads) != 0 {
		t.Fatalf("other user: %d %s", got.Code, got.Body)
	}
	got = thumbnailGet(t, handler, func(r *routesapi.Request) {
		r.Path = "/jobs/223e4567-e89b-42d3-a456-426614174000/thumbnail"
	})
	if got.Code != http.StatusOK || got.Body.String() != "{}" || len(host.reads) != 0 {
		t.Fatalf("other device: %d %s", got.Code, got.Body)
	}
	// A withdrawn permission applies at once.
	host.allowed = false
	if got = thumbnailGet(t, handler, nil); got.Code != http.StatusForbidden || got.Body.Len() != 0 {
		t.Fatalf("withdrawn: %d %s", got.Code, got.Body)
	}
	for name, tc := range map[string]struct {
		change func(*thumbnailTestHost)
		status int
	}{
		"access error":  {func(h *thumbnailTestHost) { h.checkErr = errors.New("private") }, http.StatusServiceUnavailable},
		"device denied": {func(h *thumbnailTestHost) { h.getErr = deviceapi.ErrDenied }, http.StatusForbidden},
		"device error":  {func(h *thumbnailTestHost) { h.getErr = errors.New("private") }, http.StatusConflict},
		"jobs error":    {func(h *thumbnailTestHost) { h.jobsErr = errors.New("private") }, http.StatusConflict},
	} {
		host := printingHost()
		tc.change(host)
		got := thumbnailGet(t, thumbnailRoutes(host, host, filledThumbnailCache()), nil)
		if got.Code != tc.status || got.Body.Len() != 0 {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
}

func TestThumbnailRefusesOtherRequests(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*routesapi.Request)
		status int
	}{
		"post":        {func(r *routesapi.Request) { r.Method = http.MethodPost }, http.StatusBadRequest},
		"head":        {func(r *routesapi.Request) { r.Method = http.MethodHead }, http.StatusBadRequest},
		"query":       {func(r *routesapi.Request) { r.Query = "current=1" }, http.StatusBadRequest},
		"body":        {func(r *routesapi.Request) { r.Body = []byte("{}") }, http.StatusBadRequest},
		"no accept":   {func(r *routesapi.Request) { r.Headers = nil }, http.StatusBadRequest},
		"wild accept": {func(r *routesapi.Request) { r.Headers["Accept"] = []string{"*/*"} }, http.StatusBadRequest},
		"nobody":      {func(r *routesapi.Request) { r.Principal = "" }, http.StatusForbidden},
		"empty user":  {func(r *routesapi.Request) { r.Principal = "user:" }, http.StatusForbidden},
		"module":      {func(r *routesapi.Request) { r.Principal = "module:test" }, http.StatusForbidden},
		"bad id":      {func(r *routesapi.Request) { r.Path = "/jobs/../thumbnail" }, http.StatusNotFound},
		"deeper":      {func(r *routesapi.Request) { r.Path += "/more" }, http.StatusNotFound},
		"no suffix":   {func(r *routesapi.Request) { r.Path = "/jobs/" + thumbnailTestID }, http.StatusNotFound},
	} {
		host := printingHost()
		got := thumbnailGet(t, thumbnailRoutes(host, host, filledThumbnailCache()), tc.change)
		if got.Code != tc.status || got.Body.Len() != 0 || len(host.reads) != 0 {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
}

func TestThumbnailCacheBounds(t *testing.T) {
	cache := newThumbnailCache()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cache.now = func() time.Time { return now }
	confirm := func(device string, png []byte) {
		target := thumbnailTestTarget()
		target.DeviceID = device
		cache.confirm(target, confirmedJob{host: "host", device: "job"}, x1cdispatch.Result{JobID: "job", Thumbnail: png})
		now = now.Add(time.Second)
	}
	for i := range thumbnailDevices + 2 {
		confirm(strconv.Itoa(i), thumbnailTestPNG)
	}
	_, first := cache.lookup("1")
	_, kept := cache.lookup("2")
	if len(cache.entries) != thumbnailDevices || first || !kept {
		t.Fatalf("%d entries, oldest kept %t", len(cache.entries), first)
	}
	confirm("2", thumbnailTestPNG) // replacing a device evicts no other
	if _, ok := cache.lookup("3"); !ok || len(cache.entries) != thumbnailDevices {
		t.Fatal("replacement evicted another device")
	}
	// The next confirmed start drops the earlier image, whether or not it brings a usable one.
	for device, png := range map[string][]byte{"3": nil, "4": make([]byte, 64<<10+1)} {
		confirm(device, png)
		if _, ok := cache.lookup(device); ok {
			t.Errorf("%s kept an image", device)
		}
	}
	for device, job := range map[string]confirmedJob{"5": {}, "6": {host: "host", device: "other"}} {
		target := thumbnailTestTarget()
		target.DeviceID = device
		cache.confirm(target, job, x1cdispatch.Result{JobID: "job", Thumbnail: thumbnailTestPNG})
		if _, ok := cache.lookup(device); ok {
			t.Errorf("%s accepted an unmatched host row", device)
		}
	}
	now = now.Add(thumbnailLifetime)
	if _, ok := cache.lookup("2"); ok || len(cache.entries) != 0 {
		t.Fatalf("%d entries outlived their lifetime", len(cache.entries))
	}
}

// thumbnailTestDispatcher confirms one start with a thumbnail, through the route's own ConfirmJob.
type thumbnailTestDispatcher struct {
	dispatchTestDispatcher
	png []byte
}

func (d *thumbnailTestDispatcher) Review(context.Context, x1cdispatch.Target, string) (x1cdispatch.Review, error) {
	return x1cdispatch.Review{Thumbnail: d.png}, nil
}

func (d *thumbnailTestDispatcher) Start(ctx context.Context, target x1cdispatch.Target,
	start x1cdispatch.Start) (x1cdispatch.Result, error) {
	result, err := d.dispatchTestDispatcher.Start(ctx, target, start)
	result.Thumbnail = d.png
	return result, err
}

func TestThumbnailFromDispatchRoute(t *testing.T) {
	const base = "/dispatch/" + thumbnailTestID + "/"
	started := deviceapi.Jobs{Current: &deviceapi.Job{ID: "host-job-7", DeviceJobID: "printer-job-7", State: "PRINTING"}}
	devices := &dispatchTestDevices{device: dispatchTestDevice()}
	dispatcher := &thumbnailTestDispatcher{png: thumbnailTestPNG}
	cache := newThumbnailCache()
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true},
		func() x1cdispatch.Dispatcher { return dispatcher }, cache)
	post := func(action, body string, jobs ...deviceapi.Jobs) *httptest.ResponseRecorder {
		devices.jobs = jobs
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, dispatchTestRequest(t, http.MethodPost, base+action, body))
		return recorder
	}
	review := post("review", `{"path":"/sdcard/a.gcode.3mf"}`, deviceapi.Jobs{}, deviceapi.Jobs{})
	if review.Code != http.StatusOK || !strings.Contains(review.Body.String(), `"thumbnail_png":"`+thumbnailBase64+`"`) {
		t.Fatalf("review: %d %s", review.Code, review.Body)
	}
	if _, ok := cache.lookup(thumbnailTestID); ok {
		t.Fatal("a review filled the cache")
	}
	start := `{"token":"0123456789abcdef0123456789abcdef","sha256":"` + strings.Repeat("0123456789abcdef", 4) +
		`","plate":1,"selections":[{"id":1,"source":"external"}],` +
		`"options":{"timelapse":false,"bed_leveling":true,"flow_calibration":false},"confirm":"start"}`
	if got := post("start", start, deviceapi.Jobs{}, deviceapi.Jobs{}, started); got.Code != http.StatusOK ||
		got.Body.String() != `{"job_id":"printer-job-7"}` {
		t.Fatalf("start: %d %s", got.Code, got.Body)
	}
	entry, ok := cache.lookup(thumbnailTestID)
	if !ok || entry.principal != "user:test" || entry.serial != "synthetic" || entry.epoch != 3 ||
		entry.hostJob != "host-job-7" || entry.deviceJob != "printer-job-7" || !bytes.Equal(entry.png, thumbnailTestPNG) {
		t.Fatalf("entry %t %+v", ok, entry)
	}
	// An uncertain start keeps the earlier entry, which no other job matches.
	previous := deviceapi.Jobs{Last: &deviceapi.Job{ID: "host-job-7", DeviceJobID: "printer-job-7"}}
	if got := post("start", start, previous, previous); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("uncertain start: %d", got.Code)
	}
	// The next confirmed start drops it, even without an image of its own.
	dispatcher.png = nil
	if got := post("start", start, deviceapi.Jobs{}, deviceapi.Jobs{}, started); got.Code != http.StatusOK {
		t.Fatalf("second start: %d", got.Code)
	}
	if _, ok := cache.lookup(thumbnailTestID); ok {
		t.Fatal("kept the replaced image")
	}
}

func TestThumbnailFragment(t *testing.T) {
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
	for _, want := range []string{`"/jobs/{device}/thumbnail"`, `"#/components/schemas/Thumbnail"`,
		`"maxLength":87384`} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("fragment lacks %s", want)
		}
	}
}
