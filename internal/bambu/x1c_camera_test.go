package bambu

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/skaronator/panda-connect/internal/x1ccamera"
)

var syntheticCameraPin = strings.Repeat("ab", 32)

// fakeCameras counts how cameras are built and run. A run stays live until canceled.
type fakeCameras struct {
	built, running atomic.Int64
	targets        chan [3]string
}

func newFakeCameras() (*fakeCameras, *X1CCameras) {
	f := &fakeCameras{targets: make(chan [3]string, 16)}
	return f, NewX1CCameras(func(host, pin, file string) func(context.Context, func(x1ccamera.Unit) error) error {
		f.built.Add(1)
		f.targets <- [3]string{host, pin, file}
		return func(ctx context.Context, _ func(x1ccamera.Unit) error) error {
			f.running.Add(1)
			defer f.running.Add(-1)
			<-ctx.Done()
			return ctx.Err()
		}
	})
}

func cameraMonitor(cameras *X1CCameras) *X1CMonitor {
	d := NewX1CDriver(time.Second)
	d.liveCamera = true
	d.UseCameras(cameras)
	return d
}

func cameraEndpoint(p *fakePrinter) connectorapi.Endpoint {
	options := maps.Clone(p.endpoint.Options)
	options[x1cCameraPinOption] = syntheticCameraPin
	return connectorapi.Endpoint{Address: p.endpoint.Address, Options: options}
}

func connectCamera(t *testing.T, d *X1CMonitor, endpoint connectorapi.Endpoint) connectorapi.Session {
	t.Helper()
	s, err := d.Connect(t.Context(), endpoint, d.Baseline())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !condition(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func recorded(c *X1CCameras) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sessions)
}

func startCamera(t *testing.T, f *fakeCameras, feed *x1ccamera.Feed) string {
	t.Helper()
	batch, err := feed.Poll(t.Context(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the camera to open", func() bool { return f.running.Load() == 1 })
	return batch.Epoch
}

func TestX1CCameraSessionLifecycle(t *testing.T) {
	for name, stop := range map[string]func(*fakePrinter, connectorapi.Session){
		"close":      func(_ *fakePrinter, s connectorapi.Session) { _ = s.Close() },
		"disconnect": func(p *fakePrinter, _ connectorapi.Session) { p.disconnect() },
	} {
		t.Run(name, func(t *testing.T) {
			p := x1cFake(t, "x1c-running.synthetic.json")
			f, cameras := newFakeCameras()
			endpoint := cameraEndpoint(p)
			s := connectCamera(t, cameraMonitor(cameras), endpoint)
			feed, ok := cameras.Feed("X1C-TEST-001")
			if !ok {
				t.Fatal("eligible session has no camera")
			}
			if got := <-f.targets; got != [3]string{"127.0.0.1", syntheticCameraPin, endpoint.Options["access_code_file"]} {
				t.Fatalf("target = %q", got)
			}
			if f.running.Load() != 0 {
				t.Fatal("camera opened without a viewer")
			}
			epoch := startCamera(t, f, feed)
			stop(p, s)
			eventually(t, "removal", func() bool { return recorded(cameras) == 0 && f.running.Load() == 0 })
			if _, ok := cameras.Feed("X1C-TEST-001"); ok {
				t.Fatal("ended session still has a camera")
			}
			if _, err := feed.Poll(t.Context(), epoch, 0); !errors.Is(err, x1ccamera.ErrClosed) {
				t.Fatalf("poll of an ended session: %v", err)
			}
		})
	}
}

func TestX1CCameraDuplicateSerialFailsClosed(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	_, cameras := newFakeCameras()
	d := cameraMonitor(cameras)
	first := connectCamera(t, d, cameraEndpoint(p))
	original, ok := cameras.Feed("X1C-TEST-001")
	if !ok {
		t.Fatal("no camera")
	}
	// Also a duplicate without a camera of its own makes the serial ambiguous.
	ineligible := connectCamera(t, d, p.endpoint)
	if _, ok := cameras.Feed("X1C-TEST-001"); ok {
		t.Fatal("duplicate serial has a camera")
	}
	if err := ineligible.Close(); err != nil {
		t.Fatal(err)
	}
	if feed, ok := cameras.Feed("X1C-TEST-001"); !ok || feed != original {
		t.Fatal("camera did not return")
	}
	second := connectCamera(t, d, cameraEndpoint(p))
	if _, ok := cameras.Feed("X1C-TEST-001"); ok {
		t.Fatal("duplicate serial has a camera")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if feed, ok := cameras.Feed("X1C-TEST-001"); !ok || feed == original {
		t.Fatal("remaining session has no camera of its own")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestX1CCameraRetiredDriver(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	f, cameras := newFakeCameras()
	d := cameraMonitor(cameras)
	s := connectCamera(t, d, cameraEndpoint(p))
	feed, ok := cameras.Feed("X1C-TEST-001")
	if !ok {
		t.Fatal("no camera")
	}
	startCamera(t, f, feed)
	d.RetireCameras()
	if _, ok := cameras.Feed("X1C-TEST-001"); ok {
		t.Fatal("retired driver still offers its camera")
	}
	eventually(t, "cancellation", func() bool { return f.running.Load() == 0 })
	if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
		t.Fatalf("retiring cameras broke MQTT: %+v %v", result, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// A connect that was still running on the retired driver gains no camera.
	connectCamera(t, d, cameraEndpoint(p))
	if _, ok := cameras.Feed("X1C-TEST-001"); ok {
		t.Fatal("retired driver offers a camera to a new session")
	}
}

func TestX1CCameraIneligible(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *X1CMonitor, *fakePrinter, *connectorapi.Endpoint){
		"option off": func(_ *testing.T, d *X1CMonitor, _ *fakePrinter, _ *connectorapi.Endpoint) { d.liveCamera = false },
		"no camera pin": func(_ *testing.T, _ *X1CMonitor, _ *fakePrinter, e *connectorapi.Endpoint) {
			delete(e.Options, x1cCameraPinOption)
		},
		"invalid camera pin": func(_ *testing.T, _ *X1CMonitor, _ *fakePrinter, e *connectorapi.Endpoint) {
			e.Options[x1cCameraPinOption] = "abcd"
		},
		"CA-only MQTT": func(t *testing.T, d *X1CMonitor, p *fakePrinter, e *connectorapi.Endpoint) {
			useCAOnly(t, d, p)
			*e = cameraEndpoint(p)
		},
		"neighboring firmware": func(_ *testing.T, _ *X1CMonitor, p *fakePrinter, _ *connectorapi.Endpoint) {
			p.version = []byte(strings.ReplaceAll(string(p.version), X1CCameraFirmware, "01.12.01.01"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := x1cFake(t, "x1c-running.synthetic.json")
			f, cameras := newFakeCameras()
			d := cameraMonitor(cameras)
			d.readOnlyStorage = true
			endpoint := cameraEndpoint(p)
			change(t, d, p, &endpoint)
			s := connectCamera(t, d, endpoint) // MQTT connects regardless
			if _, ok := cameras.Feed("X1C-TEST-001"); ok || f.built.Load() != 0 {
				t.Fatal("ineligible session has a camera")
			}
			if recorded(cameras) != 1 {
				t.Fatal("session was not recorded for duplicate detection")
			}
			// Storage follows its own rules only.
			_, files := s.(connectorapi.Filesystem)
			if want := name != "CA-only MQTT" && name != "neighboring firmware"; files != want {
				t.Fatalf("filesystem = %t, want %t", files, want)
			}
		})
	}
}

func TestX1CCameraKeepsCapabilities(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	_, cameras := newFakeCameras()
	for _, storage := range []bool{false, true} {
		plain := NewX1CDriver(time.Second)
		plain.readOnlyStorage = storage
		live := cameraMonitor(cameras)
		live.readOnlyStorage = storage
		a, b := connectCamera(t, plain, cameraEndpoint(p)), connectCamera(t, live, cameraEndpoint(p))
		capsA, _ := a.Capabilities()
		capsB, _ := b.Capabilities()
		_, filesA := a.(connectorapi.Filesystem)
		_, filesB := b.(connectorapi.Filesystem)
		if !reflect.DeepEqual(capsA, capsB) || filesA != filesB || filesB != storage {
			t.Fatalf("storage %t: %v %v, filesystem %t %t", storage, capsA, capsB, filesA, filesB)
		}
		if _, ok := cameras.Feed("X1C-TEST-001"); !ok {
			t.Fatal("no camera")
		}
		if err := errors.Join(a.Close(), b.Close()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestX1CCameraTarget(t *testing.T) {
	d := cameraMonitor(nil)
	options := map[string]string{"tls_fingerprint": syntheticCameraPin, x1cCameraPinOption: syntheticCameraPin}
	firmware := connectorapi.NewFirmwareLabel(X1CCameraFirmware)
	allowed := []string{"10.0.0.1:8883", "172.16.0.1:8883", "172.31.255.255:8883", "192.168.1.20:8883", "127.0.0.1:1234"}
	for _, address := range slices.Concat(allowed, []string{
		"127.0.0.2:8883", "172.32.0.1:8883", "169.254.1.1:8883", "100.64.0.1:8883", "8.8.8.8:8883", "0.0.0.0:8883",
		"localhost:8883", "printer.local:8883", "[::1]:8883", "[fd00::1]:8883", "[::ffff:192.168.1.1]:8883",
	}) {
		host, pin, ok := d.cameraTarget(firmware, address, options)
		if want := slices.Contains(allowed, address); ok != want {
			t.Errorf("%s: eligible = %t", address, ok)
		} else if ok && (pin != syntheticCameraPin || !strings.HasPrefix(address, host+":")) {
			t.Errorf("%s: target %q %q", address, host, pin)
		}
	}
	// A colon separated pin is as valid as for MQTT.
	colons := strings.TrimSuffix(strings.Repeat(hex.EncodeToString([]byte{0xab})+":", 32), ":")
	options[x1cCameraPinOption] = colons
	if _, pin, ok := d.cameraTarget(firmware, "10.0.0.1:8883", options); !ok || pin != colons {
		t.Fatal("colon separated pin refused")
	}
}

func TestX1CCameraConfig(t *testing.T) {
	for raw, want := range map[string]bool{`{}`: false, `{"live_camera":false}`: false, `{"live_camera":true}`: true} {
		d, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(raw)})
		if err != nil {
			t.Fatalf("rejected %s: %v", raw, err)
		}
		if got := d.(*X1CMonitor).liveCamera; got != want {
			t.Fatalf("%s: live_camera = %t", raw, got)
		}
	}
	for _, raw := range []string{`{"live_camera":"true"}`, `{"live_camera":1}`} {
		if _, err := NewX1C(connectorapi.Spec{Config: json.RawMessage(raw)}); !fault.HasCode(err, InvalidConfig.Code()) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
	// A driver without a record offers no camera and connects as before.
	p := x1cFake(t, "x1c-running.synthetic.json")
	d := NewX1CDriver(time.Second)
	d.liveCamera = true
	connectCamera(t, d, cameraEndpoint(p))
}
