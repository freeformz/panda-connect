package main

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

func plateDevice(n int) string { return fmt.Sprintf("123e4567-e89b-42d3-a456-%012d", n) }

func plateJob(n int) string { return fmt.Sprintf("01920000-0000-7000-8000-%012d", n) }

type platesTestHost struct {
	devices map[string]deviceapi.Device
	jobs    map[string]deviceapi.Jobs
	history map[string][]deviceapi.Job
	denied  map[string]bool

	checkErr, getErr, jobsErr, historyErr error

	calls    []string // "method device principal"
	queries  []deviceapi.JobHistoryParams
	onAccess func()
	onJobs   func()
}

func newPlatesHost() *platesTestHost {
	return &platesTestHost{devices: map[string]deviceapi.Device{}, jobs: map[string]deviceapi.Jobs{},
		history: map[string][]deviceapi.Job{}, denied: map[string]bool{}}
}

func (h *platesTestHost) add(n int) string {
	device := dispatchTestDevice()
	device.ID = plateDevice(n)
	h.devices[device.ID] = device
	return device.ID
}

func (h *platesTestHost) Get(_ context.Context, params deviceapi.GetParams) (deviceapi.Device, error) {
	h.calls = append(h.calls, "get "+params.ID+" "+params.Principal)
	return h.devices[params.ID], h.getErr
}

func (h *platesTestHost) Jobs(_ context.Context, params deviceapi.JobsParams) (deviceapi.Jobs, error) {
	h.calls = append(h.calls, "jobs "+params.ID+" "+params.Principal)
	if h.onJobs != nil {
		h.onJobs()
	}
	return h.jobs[params.ID], h.jobsErr
}

func (h *platesTestHost) JobHistory(_ context.Context, params deviceapi.JobHistoryParams) (deviceapi.JobPage, error) {
	h.calls = append(h.calls, "history "+params.ID+" "+params.Principal)
	h.queries = append(h.queries, params)
	return deviceapi.JobPage{Items: h.history[params.ID]}, h.historyErr
}

func (h *platesTestHost) Check(_ context.Context, params accessapi.CheckParams) (accessapi.Decision, error) {
	h.calls = append(h.calls, "check "+params.ObjectID+" "+params.Subject)
	if h.onAccess != nil {
		h.onAccess()
	}
	if params.Action != "operate" || params.ObjectType != "device" {
		return accessapi.Decision{}, errors.New("unexpected check")
	}
	return accessapi.Decision{Allowed: !h.denied[params.ObjectID]}, h.checkErr
}

// confirmPlate records a confirmed start of host job n with printer job "task-n" on the device, and returns its image.
func confirmPlate(cache *thumbnailCache, principal, device string, n int) []byte {
	target := x1cdispatch.Target{Principal: principal, DeviceID: device, Serial: "synthetic", Epoch: 3}
	png := fmt.Appendf(nil, "image %d", n)
	job := fmt.Sprintf("task-%d", n)
	cache.confirm(target, confirmedJob{host: plateJob(n), device: job}, x1cdispatch.Result{JobID: job, Thumbnail: png})
	return png
}

func plateRow(n int) deviceapi.Job {
	return deviceapi.Job{ID: plateJob(n), DeviceJobID: fmt.Sprintf("task-%d", n), Path: "/sdcard/same.gcode.3mf"}
}

func platesGet(t *testing.T, handler http.Handler, change func(*routesapi.Request)) *httptest.ResponseRecorder {
	t.Helper()
	return thumbnailGet(t, handler, func(r *routesapi.Request) {
		r.Path = platesRoute
		if change != nil {
			change(r)
		}
	})
}

// platesShown returns the numbers of the host jobs answered, checking each image.
func platesShown(t *testing.T, handler http.Handler) []int {
	t.Helper()
	got := platesGet(t, handler, nil)
	var answer platesAnswer
	decoder := json.NewDecoder(bytes.NewReader(got.Body.Bytes()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&answer); err != nil || got.Code != http.StatusOK || answer.Plates == nil {
		t.Fatalf("%d %s %v", got.Code, got.Body, err)
	}
	shown := []int{}
	for _, plate := range answer.Plates {
		var n int
		if _, err := fmt.Sscanf(plate.JobID, "01920000-0000-7000-8000-%d", &n); err != nil {
			t.Fatal(err)
		}
		if string(plate.Thumbnail) != fmt.Sprintf("image %d", n) {
			t.Fatalf("job %d has image %q", n, plate.Thumbnail)
		}
		shown = append(shown, n)
	}
	return shown
}

func TestPlatesCurrentLastAndHistory(t *testing.T) {
	host, cache := newPlatesHost(), newThumbnailCache()
	first, second := host.add(1), host.add(2)
	for n := 1; n <= 3; n++ {
		confirmPlate(cache, "user:test", first, n)
	}
	confirmPlate(cache, "user:test", second, 4)
	current, last := plateRow(3), plateRow(2)
	host.jobs[first] = deviceapi.Jobs{Current: &current, Last: &last}
	// The same path and plate, told apart by the job alone. The history repeats the last job.
	host.history[first] = []deviceapi.Job{last, plateRow(1)}
	fourth := plateRow(4)
	host.jobs[second] = deviceapi.Jobs{Last: &fourth}
	handler := plateRoutes(host, host, cache)

	got := platesGet(t, handler, nil)
	image := base64.StdEncoding.EncodeToString([]byte("image 4"))
	want := fmt.Sprintf(`{"job_id":%q,"thumbnail_png":%q}`, plateJob(4), image)
	if !strings.HasPrefix(got.Body.String(), `{"plates":[`+want+`,`) {
		t.Fatalf("body %s", got.Body)
	}
	if strings.Contains(got.Body.String(), "task-") || strings.Contains(got.Body.String(), first) {
		t.Fatalf("leaked an id: %s", got.Body)
	}
	host.calls, host.queries = nil, nil
	if shown := platesShown(t, handler); !slices.Equal(shown, []int{4, 3, 2, 1}) {
		t.Fatalf("shown %v", shown)
	}
	// History is read only for the device that needs it, once, as the user and without paging.
	wantCalls := []string{
		"check " + second + " user:test", "get " + second + " user:test", "jobs " + second + " user:test",
		"check " + first + " user:test", "get " + first + " user:test", "jobs " + first + " user:test",
		"history " + first + " user:test",
	}
	if !slices.Equal(host.calls, wantCalls) {
		t.Fatalf("calls %q", host.calls)
	}
	if len(host.queries) != 1 || host.queries[0] != (deviceapi.JobHistoryParams{
		Principal: "user:test", ID: first, Limit: 16,
	}) {
		t.Fatalf("queries %+v", host.queries)
	}
}

func TestPlatesMisses(t *testing.T) {
	const miss = `{"plates":[]}`
	private := errors.New("private")
	// The job is the printer's last one unless a case moves it.
	for name, change := range map[string]func(*platesTestHost, string){
		"no jobs":    func(h *platesTestHost, id string) { h.jobs[id] = deviceapi.Jobs{} },
		"denied":     func(h *platesTestHost, id string) { h.denied[id] = true },
		"access":     func(h *platesTestHost, _ string) { h.checkErr = private },
		"get":        func(h *platesTestHost, _ string) { h.getErr = private },
		"get denied": func(h *platesTestHost, _ string) { h.getErr = deviceapi.ErrDenied },
		"jobs":       func(h *platesTestHost, _ string) { h.jobsErr = deviceapi.ErrDenied },
		"history": func(h *platesTestHost, id string) {
			h.jobs[id], h.history[id], h.historyErr = deviceapi.Jobs{}, []deviceapi.Job{plateRow(1)}, private
		},
		"reused printer number": func(h *platesTestHost, id string) {
			row := plateRow(9)
			row.DeviceJobID = "task-1"
			h.jobs[id], h.history[id] = deviceapi.Jobs{Last: &row}, []deviceapi.Job{row}
		},
		"reused host row": func(h *platesTestHost, id string) { h.jobs[id].Last.DeviceJobID = "task-9" },
		"contradicting rows": func(h *platesTestHost, id string) {
			row, other := plateRow(1), plateRow(1)
			other.DeviceJobID = "task-9"
			h.jobs[id] = deviceapi.Jobs{Current: &other, Last: &row}
		},
		"other device's job": func(h *platesTestHost, id string) {
			other := h.add(2)
			h.jobs[other], h.history[other] = h.jobs[id], []deviceapi.Job{plateRow(1)}
			h.jobs[id] = deviceapi.Jobs{}
		},
		"disconnected": func(h *platesTestHost, id string) {
			device := h.devices[id]
			device.Connected = false
			h.devices[id] = device
		},
		"new epoch": func(h *platesTestHost, id string) {
			device := h.devices[id]
			device.CapabilityEpoch++
			h.devices[id] = device
		},
		"other serial": func(h *platesTestHost, id string) {
			device := h.devices[id]
			device.Serial = "other"
			h.devices[id] = device
		},
		"dispatch disabled": func(h *platesTestHost, id string) {
			h.devices[id].State["/bambu/dispatch_enabled"] = json.RawMessage(`false`)
		},
	} {
		host, cache := newPlatesHost(), newThumbnailCache()
		id := host.add(1)
		confirmPlate(cache, "user:test", id, 1)
		row := plateRow(1)
		host.jobs[id] = deviceapi.Jobs{Last: &row}
		handler := plateRoutes(host, host, cache)
		if shown := platesShown(t, handler); !slices.Equal(shown, []int{1}) {
			t.Fatalf("%s: before the change %v", name, shown)
		}
		change(host, id)
		if got := platesGet(t, handler, nil); got.Code != http.StatusOK || got.Body.String() != miss {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
}

func TestPlatesOnlyForTheStarter(t *testing.T) {
	host, cache := newPlatesHost(), newThumbnailCache()
	first, second := host.add(1), host.add(2)
	confirmPlate(cache, "user:test", first, 1)
	confirmPlate(cache, "user:other", second, 2)
	one, two := plateRow(1), plateRow(2)
	host.jobs[first], host.jobs[second] = deviceapi.Jobs{Last: &one}, deviceapi.Jobs{Last: &two}
	handler := plateRoutes(host, host, cache)
	if shown := platesShown(t, handler); !slices.Equal(shown, []int{1}) {
		t.Fatalf("shown %v", shown)
	}
	if calls := strings.Join(host.calls, ","); strings.Contains(calls, second) {
		t.Fatalf("read another operator's device: %s", calls)
	}
	host.calls = nil
	got := platesGet(t, handler, func(r *routesapi.Request) { r.Principal = "user:third" })
	if got.Code != http.StatusOK || got.Body.String() != `{"plates":[]}` || len(host.calls) != 0 {
		t.Fatalf("third user: %d %s %v", got.Code, got.Body, host.calls)
	}
	// One refused printer hides nothing of another.
	confirmPlate(cache, "user:test", second, 3)
	three := plateRow(3)
	host.jobs[second] = deviceapi.Jobs{Last: &three}
	host.denied[second] = true
	if shown := platesShown(t, handler); !slices.Equal(shown, []int{1}) {
		t.Fatalf("one denied: %v", shown)
	}
}

func TestPlatesRefusesOtherRequests(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*routesapi.Request)
		status int
	}{
		"post":        {func(r *routesapi.Request) { r.Method = http.MethodPost }, http.StatusBadRequest},
		"head":        {func(r *routesapi.Request) { r.Method = http.MethodHead }, http.StatusBadRequest},
		"query":       {func(r *routesapi.Request) { r.Query = "limit=8" }, http.StatusBadRequest},
		"body":        {func(r *routesapi.Request) { r.Body = []byte("{}") }, http.StatusBadRequest},
		"no accept":   {func(r *routesapi.Request) { r.Headers = nil }, http.StatusBadRequest},
		"wild accept": {func(r *routesapi.Request) { r.Headers["Accept"] = []string{"*/*"} }, http.StatusBadRequest},
		"two accepts": {func(r *routesapi.Request) {
			r.Headers["Accept"] = []string{"application/json", "application/json"}
		}, http.StatusBadRequest},
		"nobody":     {func(r *routesapi.Request) { r.Principal = "" }, http.StatusForbidden},
		"empty user": {func(r *routesapi.Request) { r.Principal = "user:" }, http.StatusForbidden},
		"module":     {func(r *routesapi.Request) { r.Principal = "module:test" }, http.StatusForbidden},
	} {
		host, cache := newPlatesHost(), newThumbnailCache()
		confirmPlate(cache, "user:test", host.add(1), 1)
		got := platesGet(t, plateRoutes(host, host, cache), tc.change)
		if got.Code != tc.status || got.Body.Len() != 0 || len(host.calls) != 0 {
			t.Errorf("%s: %d %s %v", name, got.Code, got.Body, host.calls)
		}
	}
}

func TestPlatesBoundsAndLifetime(t *testing.T) {
	host, cache := newPlatesHost(), newThumbnailCache()
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := start
	cache.now = func() time.Time { return now }
	id := host.add(1)
	for n := 1; n <= 10; n++ {
		confirmPlate(cache, "user:test", id, n)
		host.history[id] = append(host.history[id], plateRow(n))
		now = now.Add(time.Second)
	}
	handler := plateRoutes(host, host, cache)
	if shown := platesShown(t, handler); !slices.Equal(shown, []int{10, 9, 8, 7, 6, 5, 4, 3}) {
		t.Fatalf("shown %v", shown)
	}
	if &cache.recent[0].png[0] != &cache.entries[id].png[0] {
		t.Fatal("the image was copied")
	}

	// A new start without an image drops the device's thumbnail, and keeps the images of earlier jobs.
	target := x1cdispatch.Target{Principal: "user:test", DeviceID: id, Serial: "synthetic", Epoch: 3}
	cache.confirm(target, confirmedJob{host: plateJob(11), device: "task-11"}, x1cdispatch.Result{JobID: "task-11"})
	if _, ok := cache.lookup(id); ok || len(cache.recent) != platesLimit {
		t.Fatalf("%d recent", len(cache.recent))
	}
	// A new start of a host row that is already held drops the earlier image, with or without one of its own.
	cache.confirm(target, confirmedJob{host: plateJob(10), device: "task-10"}, x1cdispatch.Result{JobID: "task-10"})
	cache.confirm(target, confirmedJob{host: plateJob(9), device: "task-9"}, x1cdispatch.Result{JobID: "other"})
	confirmPlate(cache, "user:test", id, 8)
	if shown := platesShown(t, handler); !slices.Equal(shown, []int{8, 7, 6, 5, 4, 3}) {
		t.Fatalf("after replacement %v", shown)
	}
	// An uncanonical host id is never listed, though the device's own route keeps it.
	for _, host := range []string{"host-job-1", thumbnailTestID, strings.Replace(plateJob(1), "8000", "800A", 1)} {
		before := len(cache.recent)
		cache.confirm(target, confirmedJob{host: host, device: "job"},
			x1cdispatch.Result{JobID: "job", Thumbnail: thumbnailTestPNG})
		if _, ok := cache.lookup(id); !ok || len(cache.recent) != before {
			t.Errorf("%s was listed", host)
		}
	}

	// Job n was confirmed n-1 seconds after the start, and job 8 again after all of them.
	now = start.Add(thumbnailLifetime + 5*time.Second)
	if shown := platesShown(t, handler); !slices.Equal(shown, []int{8, 7}) {
		t.Fatalf("near expiry %v", shown)
	}
	now = start.Add(thumbnailLifetime + 10*time.Second)
	host.calls = nil
	if shown := platesShown(t, handler); len(shown) != 0 || len(host.calls) != 0 || len(cache.recent) != 0 {
		t.Fatalf("expired %v %v", shown, host.calls)
	}
}

func TestPlatesConcurrentInvalidation(t *testing.T) {
	for name, tc := range map[string]struct {
		during func(*thumbnailCache, string, *time.Time)
		want   []int
	}{
		"replaced": {func(c *thumbnailCache, id string, _ *time.Time) { confirmPlate(c, "user:test", id, 1) }, []int{2}},
		"expired": {func(_ *thumbnailCache, _ string, now *time.Time) {
			*now = now.Add(thumbnailLifetime)
		}, []int{}},
		"evicted": {func(c *thumbnailCache, id string, _ *time.Time) {
			for n := 3; n < 3+platesLimit-1; n++ {
				confirmPlate(c, "user:test", id, n)
			}
		}, []int{2}},
	} {
		host, cache := newPlatesHost(), newThumbnailCache()
		now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		cache.now = func() time.Time { return now }
		id := host.add(1)
		confirmPlate(cache, "user:test", id, 1)
		confirmPlate(cache, "user:test", id, 2)
		one, two := plateRow(1), plateRow(2)
		host.jobs[id] = deviceapi.Jobs{Current: &two, Last: &one}
		// The cache is not locked while the host is read.
		host.onJobs = func() { tc.during(cache, id, &now) }
		if shown := platesShown(t, plateRoutes(host, host, cache)); !slices.Equal(shown, tc.want) {
			t.Errorf("%s: %v, want %v", name, shown, tc.want)
		}
	}
}

func TestPlatesBusyAndCanceled(t *testing.T) {
	host, cache := newPlatesHost(), newThumbnailCache()
	id := host.add(1)
	confirmPlate(cache, "user:test", id, 1)
	confirmPlate(cache, "user:test", host.add(2), 2)
	entered, release := make(chan struct{}, platesSlots), make(chan struct{})
	handler := plateRoutes(host, plateAccess(func(context.Context) {
		entered <- struct{}{}
		<-release
	}), cache)
	done := make(chan struct{})
	for range platesSlots {
		go func() {
			defer func() { done <- struct{}{} }()
			request, err := (routesapi.Request{Method: http.MethodGet, Path: platesRoute, Principal: "user:test",
				Headers: map[string][]string{"Accept": {"application/json"}}}).HTTP(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			handler.ServeHTTP(httptest.NewRecorder(), request)
		}()
		<-entered
	}
	if got := platesGet(t, handler, nil); got.Code != http.StatusConflict || got.Body.Len() != 0 {
		t.Fatalf("busy: %d %s", got.Code, got.Body)
	}
	close(release)
	for range platesSlots {
		<-done
	}

	// A canceled request reads nothing further.
	ctx, cancel := context.WithCancel(t.Context())
	host = newPlatesHost()
	host.add(1)
	host.add(2)
	host.onAccess = cancel
	request, err := (routesapi.Request{Method: http.MethodGet, Path: platesRoute, Principal: "user:test",
		Headers: map[string][]string{"Accept": {"application/json"}}}).HTTP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	plateRoutes(host, host, cache).ServeHTTP(recorder, request)
	checks := 0
	for _, call := range host.calls {
		if strings.HasPrefix(call, "check ") {
			checks++
		}
	}
	if recorder.Code != http.StatusServiceUnavailable || recorder.Body.Len() != 0 || checks != 1 {
		t.Fatalf("canceled: %d %s %v", recorder.Code, recorder.Body, host.calls)
	}
}

type plateAccess func(context.Context)

func (a plateAccess) Check(ctx context.Context, _ accessapi.CheckParams) (accessapi.Decision, error) {
	a(ctx)
	return accessapi.Decision{}, nil
}

// The largest answer fits the route's body limit, and one frame of the wire.
func TestPlatesLargestAnswer(t *testing.T) {
	host, cache := newPlatesHost(), newThumbnailCache()
	image := bytes.Repeat([]byte{0xff}, x1cpreview.ThumbnailMaxBytes)
	for n := 1; n <= platesLimit; n++ {
		id := host.add(n)
		job := fmt.Sprintf("task-%d", n)
		cache.confirm(x1cdispatch.Target{Principal: "user:test", DeviceID: id, Serial: "synthetic", Epoch: 3},
			confirmedJob{host: plateJob(n), device: job}, x1cdispatch.Result{JobID: job, Thumbnail: image})
		row := plateRow(n)
		host.jobs[id] = deviceapi.Jobs{Last: &row}
	}
	params, err := json.Marshal(routesapi.Request{Method: http.MethodGet, Path: platesRoute, Principal: "user:test",
		Headers: map[string][]string{"Accept": {"application/json"}}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := routesapi.Serve(plateRoutes(host, host, cache))(t.Context(), wirerpc.Call{Params: params})
	if err != nil {
		t.Fatal(err)
	}
	response, ok := result.(routesapi.Response)
	if !ok || response.Status != http.StatusOK || response.Validate() != nil {
		t.Fatalf("response %d %d", response.Status, len(response.Body))
	}
	var answer platesAnswer
	if err := json.Unmarshal(response.Body, &answer); err != nil || len(answer.Plates) != platesLimit {
		t.Fatalf("%d plates %v", len(answer.Plates), err)
	}
	raw, err := json.Marshal(response)
	if err != nil || len(raw) > 1<<20-4096 {
		t.Fatalf("result is %d bytes %v", len(raw), err)
	}
	t.Logf("body %d bytes, result %d bytes", len(response.Body), len(raw))
}

func TestPlatesFromDispatchRoute(t *testing.T) {
	const base = "/dispatch/" + thumbnailTestID + "/"
	started := deviceapi.Jobs{Current: &deviceapi.Job{ID: plateJob(7), DeviceJobID: "printer-job-7", State: "PRINTING"}}
	devices := &dispatchTestDevices{device: dispatchTestDevice()}
	dispatcher := &thumbnailTestDispatcher{png: thumbnailTestPNG}
	cache := newThumbnailCache()
	handler := dispatchRoutes(devices, dispatchTestAccess{allowed: true},
		func() x1cdispatch.Dispatcher { return dispatcher }, cache)
	devices.jobs = []deviceapi.Jobs{{}, {}, started}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, dispatchTestRequest(t, http.MethodPost, base+"start",
		`{"token":"0123456789abcdef0123456789abcdef","sha256":"`+strings.Repeat("0123456789abcdef", 4)+
			`","plate":1,"selections":[{"id":1,"source":"external"}],`+
			`"options":{"timelapse":false,"bed_leveling":true,"flow_calibration":false},"confirm":"start"}`))
	if recorder.Code != http.StatusOK {
		t.Fatalf("start %d", recorder.Code)
	}
	host := newPlatesHost()
	host.devices[thumbnailTestID] = dispatchTestDevice()
	host.jobs[thumbnailTestID] = started
	want := fmt.Sprintf(`{"plates":[{"job_id":%q,"thumbnail_png":%q}]}`, plateJob(7), thumbnailBase64)
	if got := platesGet(t, plateRoutes(host, host, cache), nil); got.Body.String() != want {
		t.Fatalf("%d %s", got.Code, got.Body)
	}
}

func TestPlatesFragment(t *testing.T) {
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
	for _, want := range []string{`"/jobs/plates"`, `"operationId":"pandaJobPlates"`,
		`"#/components/schemas/Plates"`, `"maxItems":8`} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("fragment lacks %s", want)
		}
	}
}
