package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/skaronator/panda-connect/internal/bambu"
	"github.com/skaronator/panda-connect/internal/x1ccamera"
	"github.com/skaronator/panda-connect/internal/x1ccamera/rtsp"
)

const testDevice = "0f8b6e2a-4c1d-4e7a-9b3f-2a5d8c6e1f40"

func cameraDevice() deviceapi.Device {
	return deviceapi.Device{
		ID: testDevice, Kind: "printer", Driver: "panda-connect", Vendor: "Bambu Lab", Model: "X1 Carbon",
		Firmware: "01.12.01.00", Connected: true, Serial: "X1C-TEST-001",
	}
}

type fakeDevices struct {
	mu     sync.Mutex
	device deviceapi.Device
	err    error
	block  chan struct{} // if set, Get waits for it or its context
	calls  []deviceapi.GetParams
}

func (f *fakeDevices) Get(ctx context.Context, params deviceapi.GetParams) (deviceapi.Device, error) {
	f.mu.Lock()
	f.calls = append(f.calls, params)
	device, err, block := f.device, f.err, f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return deviceapi.Device{}, ctx.Err()
		}
	}
	return device, err
}

func (f *fakeDevices) called() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeAccess struct {
	mu      sync.Mutex
	allowed bool
	err     error
	calls   []accessapi.CheckParams
}

func (f *fakeAccess) Check(_ context.Context, params accessapi.CheckParams) (accessapi.Decision, error) {
	f.mu.Lock()
	f.calls = append(f.calls, params)
	f.mu.Unlock()
	return accessapi.Decision{Allowed: f.allowed}, f.err
}

func (f *fakeAccess) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeFeeds map[string]*x1ccamera.Feed

func (f fakeFeeds) Feed(serial string) (*x1ccamera.Feed, bool) {
	feed, ok := f[serial]
	return feed, ok
}

// fakeCamera emits its units on every run and then either fails with err or stays live until canceled.
type fakeCamera struct {
	units []x1ccamera.Unit
	err   error
	runs  atomic.Int64
}

func (c *fakeCamera) source(ctx context.Context, emit func(x1ccamera.Unit) error) error {
	c.runs.Add(1)
	for _, unit := range c.units {
		if err := emit(unit); err != nil {
			return err
		}
	}
	if c.err != nil {
		return c.err
	}
	<-ctx.Done()
	return ctx.Err()
}

func cameraCall(t *testing.T, handler http.Handler, call routesapi.Request) *httptest.ResponseRecorder {
	t.Helper()
	request, err := call.HTTP(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	header := response.Header()
	mediaType, body := cameraMediaType, ""
	if response.Code == http.StatusBadGateway { // byte for byte what the UI relies on
		mediaType = "application/problem+json"
		body = `{"status":502,"code":"panda.camera/TRUST_REFUSED",` +
			`"title":"Camera verification failed","retryable":false}`
	}
	if header.Get("Cache-Control") != "no-store" || header.Get("Content-Type") != mediaType {
		t.Fatalf("status %d headers = %v", response.Code, header)
	}
	if response.Code != http.StatusOK && response.Body.String() != body {
		t.Fatalf("status %d carries %q", response.Code, response.Body)
	}
	return response
}

func cameraGet(query string) routesapi.Request {
	return routesapi.Request{
		Method: http.MethodGet, Path: "/camera/" + testDevice, Query: query, Principal: "user:synthetic",
		Headers: map[string][]string{"Accept": {cameraMediaType}},
	}
}

func decodeBatch(t *testing.T, response *httptest.ResponseRecorder) cameraBatch {
	t.Helper()
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	if !strings.Contains(response.Body.String(), `"units":[`) {
		t.Fatalf("units is not an array: %.200s", response.Body)
	}
	var batch cameraBatch
	if err := json.Unmarshal(response.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	return batch
}

// cameraTest runs test in a synctest bubble with one synthetic camera behind the route.
func cameraTest(t *testing.T, camera *fakeCamera, test func(t *testing.T, handler http.Handler, devices *fakeDevices)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer synctest.Wait()
		defer cancel()
		devices := &fakeDevices{device: cameraDevice()}
		feeds := fakeFeeds{"X1C-TEST-001": x1ccamera.NewFeed(ctx, camera.source)}
		test(t, cameraRoutes(devices, feeds), devices)
	})
}

func TestNativeCameraBindingAndObserveCheck(t *testing.T) {
	devices := &fakeDevices{device: cameraDevice()}
	access := &fakeAccess{allowed: true}
	binding := &cameraBinding{}
	binding.set(bambu.NativeCameraConfig{Name: "x1c", Device: testDevice}, true)
	handler := cameraRoutesConfigured(devices, fakeFeeds{}, access, binding)
	if got := cameraCall(t, handler, cameraGet("")).Code; got != http.StatusOK {
		t.Fatalf("legacy metadata status = %d", got)
	}
	if got := cameraCall(t, handler, cameraGet("camera=x1c")).Code; got != http.StatusOK {
		t.Fatalf("native metadata status = %d", got)
	}
	if access.count() != 2 {
		t.Fatalf("observe checks = %d, want 2", access.count())
	}
	access.mu.Lock()
	for _, call := range access.calls {
		if call.Action != "observe" || call.ObjectType != "device" || call.ObjectID != "x1c" || call.Subject != "user:synthetic" {
			t.Fatalf("access check = %+v", call)
		}
	}
	access.mu.Unlock()
	if got := cameraCall(t, handler, cameraGet("camera=other")).Code; got != http.StatusNotFound {
		t.Fatalf("wrong native camera status = %d", got)
	}
	access.allowed = false
	if got := cameraCall(t, handler, cameraGet("")).Code; got != http.StatusForbidden {
		t.Fatalf("denied legacy status = %d", got)
	}
	if got := cameraCall(t, handler, cameraGet("camera=x1c")).Code; got != http.StatusForbidden {
		t.Fatalf("denied native status = %d", got)
	}
	access.allowed = true
	access.err = errors.New("access unavailable")
	if got := cameraCall(t, handler, cameraGet("camera=x1c")).Code; got != http.StatusServiceUnavailable {
		t.Fatalf("access error native status = %d", got)
	}
	if got := cameraCall(t, cameraRoutesConfigured(devices, fakeFeeds{}, nil, binding), cameraGet("")).Code; got != http.StatusServiceUnavailable {
		t.Fatalf("nil access legacy status = %d", got)
	}
}

func TestNativeCameraConcurrentRebindIsDenied(t *testing.T) {
	devices := &fakeDevices{device: cameraDevice(), block: make(chan struct{})}
	access := &fakeAccess{allowed: true}
	binding := &cameraBinding{}
	binding.set(bambu.NativeCameraConfig{Name: "x1c", Device: testDevice}, true)
	handler := cameraRoutesConfigured(devices, fakeFeeds{}, access, binding)
	request, err := cameraGet("camera=x1c").HTTP(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(response, request)
		close(done)
	}()
	for devices.called() == 0 {
		time.Sleep(time.Millisecond)
	}
	binding.set(bambu.NativeCameraConfig{Name: "replacement", Device: testDevice}, true)
	close(devices.block)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("request did not finish after rebind")
	}
	if response.Code != http.StatusConflict {
		t.Fatalf("rebound request status = %d, want %d", response.Code, http.StatusConflict)
	}
}

func TestCameraMetadataAndStream(t *testing.T) {
	camera := &fakeCamera{units: []x1ccamera.Unit{
		{Data: []byte{0, 0, 0, 1, 0x65, 0xfb}, Timestamp: 1<<32 - 1, Key: true},
		{Data: []byte{0, 0, 0, 1, 0x41}, Timestamp: 2999},
	}}
	cameraTest(t, camera, func(t *testing.T, handler http.Handler, devices *fakeDevices) {
		metadata := cameraCall(t, handler, cameraGet(""))
		synctest.Wait()
		if metadata.Code != http.StatusOK || metadata.Body.String() != "{\"enabled\":true}\n" || camera.runs.Load() != 0 {
			t.Fatalf("metadata = %d %q, %d camera runs", metadata.Code, metadata.Body, camera.runs.Load())
		}
		first := decodeBatch(t, cameraCall(t, handler, cameraGet("start=1")))
		if first.Epoch == "" || first.After != 0 || first.Reset || len(first.Units) != 0 {
			t.Fatalf("start = %+v", first)
		}
		synctest.Wait()
		response := cameraCall(t, handler, cameraGet("epoch="+first.Epoch+"&after=0"))
		batch := decodeBatch(t, response)
		if batch.Epoch != first.Epoch || batch.After != 2 || !batch.Reset || len(batch.Units) != 2 ||
			!batch.Units[0].Key || batch.Units[0].Timestamp != 1<<32-1 {
			t.Fatalf("poll = %+v", batch)
		}
		if want := `"data":"` + base64.StdEncoding.EncodeToString(camera.units[0].Data) + `"`; !strings.Contains(
			response.Body.String(), want) {
			t.Fatalf("body %q lacks %s", response.Body, want)
		}
		empty := decodeBatch(t, cameraCall(t, handler, cameraGet("after=2&epoch="+first.Epoch)))
		if empty.After != 2 || empty.Reset || len(empty.Units) != 0 {
			t.Fatalf("empty poll = %+v", empty)
		}
		for _, query := range []string{"epoch=" + first.Epoch + "&after=3", "epoch=unknown_-9&after=0",
			"epoch=unknown&after=9007199254740991"} {
			if code := cameraCall(t, handler, cameraGet(query)).Code; code != http.StatusConflict {
				t.Fatalf("%s: %d", query, code)
			}
		}
		if camera.runs.Load() != 1 {
			t.Fatalf("camera runs = %d", camera.runs.Load())
		}
		if devices.called() != 7 {
			t.Fatalf("device.get calls = %d, want one per request", devices.called())
		}
		for _, call := range devices.calls {
			if call.Principal != "user:synthetic" || call.ID != testDevice {
				t.Fatalf("device.get = %+v", call)
			}
		}
		// Polling stops, the stream ends and polling its epoch does not reopen it.
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if code := cameraCall(t, handler, cameraGet("epoch="+first.Epoch+"&after=2")).Code; code != http.StatusConflict ||
			camera.runs.Load() != 1 {
			t.Fatalf("idle poll = %d, %d camera runs", code, camera.runs.Load())
		}
	})
}

func TestCameraRefusesInvalidRequests(t *testing.T) {
	camera := &fakeCamera{}
	cameraTest(t, camera, func(t *testing.T, handler http.Handler, devices *fakeDevices) {
		check := func(name string, call routesapi.Request, want int) {
			t.Helper()
			if got := cameraCall(t, handler, call).Code; got != want {
				t.Errorf("%s: status %d, want %d", name, got, want)
			}
		}
		for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodDelete, http.MethodOptions} {
			call := cameraGet("start=1")
			call.Method = method
			check(method, call, http.StatusBadRequest)
		}
		for path, want := range map[string]int{
			"/":                                      http.StatusNotFound,
			"/camera":                                http.StatusNotFound,
			"//camera/" + testDevice:                 http.StatusNotFound,
			"/camera/" + testDevice + "/":            http.StatusNotFound,
			"/camera/../" + testDevice:               http.StatusNotFound,
			"/camera/":                               http.StatusBadRequest,
			"/camera/" + strings.ToUpper(testDevice): http.StatusBadRequest,
			"/camera/0f8b6e2a-4c1d-1e7a-9b3f-2a5d8c6e1f40":   http.StatusBadRequest, // not version 4
			"/camera/0f8b6e2a-4c1d-4e7a-cb3f-2a5d8c6e1f40":   http.StatusBadRequest, // not variant 1
			"/camera/0f8b6e2a4c1d4e7a9b3f2a5d8c6e1f40":       http.StatusBadRequest,
			"/camera/{0f8b6e2a-4c1d-4e7a-9b3f-2a5d8c6e1f40}": http.StatusBadRequest,
		} {
			call := cameraGet("start=1")
			call.Path = path
			check(path, call, want)
		}
		for _, accept := range [][]string{nil, {""}, {"*/*"}, {"application/json"}, {"application/*"},
			{cameraMediaType + ", */*"}, {cameraMediaType, "*/*"}} {
			call := cameraGet("start=1")
			call.Headers = map[string][]string{"Accept": accept}
			check(fmt.Sprint(accept), call, http.StatusNotAcceptable)
		}
		long := strings.Repeat("a", 65)
		for _, query := range []string{
			"&", "start", "start=", "start=0", "start=true", "start=1&start=1", "start=1&after=0", "start=1&x=1",
			"epoch=a", "after=0", "epoch=a&after=0&start=1", "epoch=a&epoch=a&after=0", "epoch=a&after=0&after=0",
			"epoch=&after=0", "epoch=a.b&after=0", "epoch=%C3%A9&after=0", "epoch=a+b&after=0", "epoch=" + long + "&after=0",
			"epoch=a&after=", "epoch=a&after=-1", "epoch=a&after=%2B1", "epoch=a&after=1.5", "epoch=a&after=1e3",
			"epoch=a&after=0x1", "epoch=a&after=9007199254740992", "epoch=a&after=18446744073709551616",
			"epoch=a;after=0", "epoch=%zz&after=0", "after=0&x=1", "epoch=a&after=0&extra=1",
			"camera=", "camera=&start=1", "camera=x1c&start=1&extra=1", "camera=x1c&epoch=a&after=0&extra=1", "camera=x_1c",
		} {
			check("?"+query, cameraGet(query), http.StatusBadRequest)
		}
		anonymous := cameraGet("start=1")
		anonymous.Principal = ""
		anonymous.Headers["X-Principal"] = []string{"user:forged"}
		check("no principal", anonymous, http.StatusUnauthorized)
		synctest.Wait()
		if devices.called() != 0 || camera.runs.Load() != 0 {
			t.Fatalf("refused requests made %d lookups and %d camera runs", devices.called(), camera.runs.Load())
		}
		if got := cameraCall(t, handler, cameraGet("epoch="+long[:64]+"&after=0")).Code; got != http.StatusConflict {
			t.Errorf("longest epoch = %d", got)
		}
	})
}

func TestCameraAuthorizationAndEligibility(t *testing.T) {
	camera := &fakeCamera{}
	cameraTest(t, camera, func(t *testing.T, handler http.Handler, devices *fakeDevices) {
		for err, want := range map[error]int{
			fmt.Errorf("private: %w", deviceapi.ErrDenied):   http.StatusForbidden,
			fmt.Errorf("private: %w", deviceapi.ErrNoDevice): http.StatusNotFound,
			deviceapi.ErrBusy:          http.StatusTooManyRequests,
			deviceapi.ErrNotReady:      http.StatusServiceUnavailable,
			errors.New("private path"): http.StatusServiceUnavailable,
		} {
			devices.err = err
			for _, query := range []string{"", "start=1", "epoch=a&after=0"} {
				if got := cameraCall(t, handler, cameraGet(query)).Code; got != want {
					t.Errorf("%v ?%s: %d, want %d", err, query, got, want)
				}
			}
		}
		devices.err = nil

		// Not a printer of this module: unavailable.
		for name, change := range map[string]func(*deviceapi.Device){
			"other id":     func(d *deviceapi.Device) { d.ID = "11111111-2222-4333-8444-555555555555" },
			"other driver": func(d *deviceapi.Device) { d.Driver = "pandalink" },
			"other kind":   func(d *deviceapi.Device) { d.Kind = "camera" },
			"other vendor": func(d *deviceapi.Device) { d.Vendor = "Other" },
			"other model":  func(d *deviceapi.Device) { d.Model = "X1E" },
			"retired":      func(d *deviceapi.Device) { d.Retired = true },
		} {
			devices.device = cameraDevice()
			change(&devices.device)
			for _, query := range []string{"", "start=1"} {
				if got := cameraCall(t, handler, cameraGet(query)).Code; got != http.StatusNotFound {
					t.Errorf("%s ?%s: %d", name, query, got)
				}
			}
		}
		// A printer of this module without an eligible live session: disabled.
		for name, change := range map[string]func(*deviceapi.Device){
			"disconnected":   func(d *deviceapi.Device) { d.Connected = false },
			"firmware":       func(d *deviceapi.Device) { d.Firmware = "01.12.01.01" },
			"no serial":      func(d *deviceapi.Device) { d.Serial = "" },
			"other serial":   func(d *deviceapi.Device) { d.Serial = "X1C-TEST-002" },
			"serial by case": func(d *deviceapi.Device) { d.Serial = "x1c-test-001" },
		} {
			devices.device = cameraDevice()
			change(&devices.device)
			metadata := cameraCall(t, handler, cameraGet(""))
			if metadata.Code != http.StatusOK || metadata.Body.String() != "{\"enabled\":false}\n" {
				t.Errorf("%s: metadata %d %q", name, metadata.Code, metadata.Body)
			}
			for _, query := range []string{"start=1", "epoch=a&after=0"} {
				if got := cameraCall(t, handler, cameraGet(query)).Code; got != http.StatusConflict {
					t.Errorf("%s ?%s: %d", name, query, got)
				}
			}
		}
		synctest.Wait()
		if camera.runs.Load() != 0 {
			t.Fatalf("camera runs = %d", camera.runs.Load())
		}
	})
}

func TestCameraFailuresAreNotRetried(t *testing.T) {
	for name, test := range map[string]struct {
		err  error
		want int
	}{
		"pin":         {rtsp.ErrPin, http.StatusBadGateway},
		"auth":        {rtsp.ErrAuth, http.StatusBadGateway},
		"unavailable": {rtsp.ErrUnavailable, http.StatusServiceUnavailable},
		"other":       {errors.New("private address"), http.StatusServiceUnavailable},
		"wrapped pin": {fmt.Errorf("private address: %w", rtsp.ErrPin), http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			camera := &fakeCamera{err: test.err}
			cameraTest(t, camera, func(t *testing.T, handler http.Handler, _ *fakeDevices) {
				first := decodeBatch(t, cameraCall(t, handler, cameraGet("start=1")))
				synctest.Wait()
				for _, query := range []string{"epoch=" + first.Epoch + "&after=0", "start=1"} {
					if got := cameraCall(t, handler, cameraGet(query)).Code; got != test.want {
						t.Fatalf("?%s: %d, want %d", query, got, test.want)
					}
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if camera.runs.Load() != 1 {
					t.Fatalf("camera runs = %d", camera.runs.Load())
				}
				// Only a transient failure lets a later explicit start try once more.
				got := cameraCall(t, handler, cameraGet("start=1")).Code
				synctest.Wait()
				runs := int64(1)
				if test.want == http.StatusServiceUnavailable {
					runs = 2
					if got != http.StatusOK {
						t.Fatalf("later start = %d", got)
					}
				} else if got != test.want {
					t.Fatalf("later start = %d", got)
				}
				if camera.runs.Load() != runs {
					t.Fatalf("camera runs = %d, want %d", camera.runs.Load(), runs)
				}
			})
		})
	}
}

func TestCameraBoundsConcurrentAndSlowLookups(t *testing.T) {
	cameraTest(t, &fakeCamera{}, func(t *testing.T, handler http.Handler, devices *fakeDevices) {
		devices.block = make(chan struct{})
		began := time.Now()
		codes := make(chan int, cameraSlots)
		for range cameraSlots {
			go func() { codes <- cameraCall(t, handler, cameraGet("")).Code }()
		}
		synctest.Wait()
		if got := cameraCall(t, handler, cameraGet("")).Code; got != http.StatusTooManyRequests ||
			devices.called() != cameraSlots || time.Since(began) != 0 {
			t.Fatalf("excess request = %d after %v, %d lookups", got, time.Since(began), devices.called())
		}
		for range cameraSlots {
			if got := <-codes; got != http.StatusServiceUnavailable {
				t.Fatalf("slow lookup = %d", got)
			}
		}
		if time.Since(began) != cameraLookupTimeout {
			t.Fatalf("lookup took %v", time.Since(began))
		}
		close(devices.block)
		if got := cameraCall(t, handler, cameraGet("")).Code; got != http.StatusOK {
			t.Fatalf("after release = %d", got)
		}
	})
}

// The largest batch a feed delivers fits the answer bounds.
func TestCameraLargestAnswer(t *testing.T) {
	for name, count := range map[string]int{"one unit": 1, "most units": 32} {
		t.Run(name, func(t *testing.T) {
			camera := &fakeCamera{}
			for i := range count {
				size := (512 << 10) / count
				if i == 0 {
					size += (512 << 10) % count
				}
				camera.units = append(camera.units, x1ccamera.Unit{
					Data: []byte(strings.Repeat("\xff", size)), Timestamp: 1<<32 - 1, Key: i == 0,
				})
			}
			cameraTest(t, camera, func(t *testing.T, handler http.Handler, _ *fakeDevices) {
				first := decodeBatch(t, cameraCall(t, handler, cameraGet("start=1")))
				synctest.Wait()
				response := cameraCall(t, handler, cameraGet("epoch="+first.Epoch+"&after=0"))
				batch := decodeBatch(t, response)
				total := 0
				for _, unit := range batch.Units {
					total += len(unit.Data)
				}
				if len(batch.Units) != count || total != 512<<10 || response.Body.Len() >= 740<<10 {
					t.Fatalf("%d units, %d bytes, %d byte answer", len(batch.Units), total, response.Body.Len())
				}
				wire, err := json.Marshal(routesapi.Response{
					Status: response.Code, Headers: response.Header(), Body: response.Body.Bytes(),
				})
				if err != nil {
					t.Fatal(err)
				}
				// Leave room for the JSON-RPC envelope around the result.
				if len(wire) > 1<<20-4096 {
					t.Fatalf("wire result is %d bytes", len(wire))
				}
			})
		})
	}
}

func TestCameraFragment(t *testing.T) {
	raw, err := cameraFragment()
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := routesapi.ParseFragment(raw)
	if err != nil {
		t.Fatal(err)
	}
	if paths := fragment.Paths(); len(paths) != 1 || paths[0] != "/camera/{device}" {
		t.Fatalf("paths = %v", paths)
	}
	if !strings.Contains(string(raw), `"`+problemMediaType+`"`) ||
		!strings.Contains(string(raw), `"panda.camera/TRUST_REFUSED"`) {
		t.Fatalf("fragment lacks the trust problem: %s", raw)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil || document["openapi"] != "3.1.0" ||
		document["info"].(map[string]any)["version"] != string(bambu.X1CModuleVersion) {
		t.Fatalf("document = %v %v", document, err)
	}
}
