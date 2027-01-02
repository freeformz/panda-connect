package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/driverwire"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
	"github.com/skaronator/panda-connect/internal/bambu"
	"github.com/skaronator/panda-connect/internal/x1ccamera"
)

type pipeChannel struct{ r, w *os.File }

func (p pipeChannel) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p pipeChannel) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p pipeChannel) Close() error                { return errors.Join(p.r.Close(), p.w.Close()) }

// The camera route and the driver share one module session, with synthetic MQTT and camera.
func TestCameraOverWire(t *testing.T) {
	hostReads, childWrites, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	childReads, hostWrites, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	hostEnd, childEnd := pipeChannel{hostReads, hostWrites}, pipeChannel{childReads, childWrites}

	type target struct{ host, pin, file string }
	targets := make(chan target, 8)
	canceled := make(chan struct{}, 8)
	unit := x1ccamera.Unit{Data: []byte(strings.Repeat("\x00", 512<<10)), Timestamp: 7, Key: true}
	cameras := bambu.NewX1CCameras(func(host, pin, file string) func(context.Context, func(x1ccamera.Unit) error) error {
		return func(ctx context.Context, emit func(x1ccamera.Unit) error) error {
			targets <- target{host, pin, file}
			if err := emit(unit); err != nil {
				return err
			}
			<-ctx.Done()
			canceled <- struct{}{}
			return ctx.Err()
		}
	})

	printer := startFakeMQTT(t, "X1C-WIRE-001", "x1c-version.synthetic.json", "x1c-running.synthetic.json")
	options := maps.Clone(printer.endpoint.Options)
	options["camera_tls_fingerprint"] = hex.EncodeToString(make([]byte, 32))
	endpoint := connectorapi.Endpoint{Address: printer.endpoint.Address, Options: options}

	client := driverwire.NewClient()
	methods := client.Handlers()
	methods[deviceapi.MethodGet] = func(_ context.Context, call wirerpc.Call) (any, error) {
		var params deviceapi.GetParams
		if err := json.Unmarshal(call.Params, &params); err != nil {
			return nil, err
		}
		if params.Principal != "user:observer" {
			return nil, &wirerpc.Error{Code: deviceapi.CodeDenied, Message: "denied"}
		}
		device := cameraDevice()
		device.Serial = "X1C-WIRE-001"
		return device, nil
	}
	host, err := wirerpc.NewConn(hostEnd, wirerpc.Options{Role: wirerpc.RoleHost, Methods: methods})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, childEnd, cameras, slog.New(slog.DiscardHandler)) }()
	go func() { _ = host.Serve(ctx) }()
	defer func() {
		_ = host.Close()
		cancel()
		_ = hostEnd.Close()
		<-served
		_ = childEnd.Close()
	}()

	call := func(method wirerpc.Method, params any) json.RawMessage {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		raw, err := host.Call(ctx, method, params)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return raw
	}
	get := func(query, principal string) routesapi.Response {
		t.Helper()
		request := cameraGet(query)
		request.Principal = principal
		raw := call(routesapi.MethodServe, request)
		if len(raw) > 1<<20-4096 {
			t.Fatalf("result is %d bytes", len(raw))
		}
		var response routesapi.Response
		if err := json.Unmarshal(raw, &response); err != nil {
			t.Fatal(err)
		}
		headers := routesapi.ResponseHeaders(response.Headers)
		if http.Header(headers).Get("Content-Type") != cameraMediaType ||
			http.Header(headers).Get("Cache-Control") != "no-store" {
			t.Fatalf("headers = %v", headers)
		}
		return response
	}
	enabled := func() string {
		t.Helper()
		response := get("", "user:observer")
		if response.Status != http.StatusOK {
			t.Fatalf("metadata status = %d", response.Status)
		}
		return strings.TrimSpace(string(response.Body))
	}

	var info wirerpc.Info
	if err := json.Unmarshal(call(wirerpc.MethodInfo, nil), &info); err != nil {
		t.Fatal(err)
	}
	if err := info.Validate(); err != nil || !info.Answers(routesapi.MethodServe) ||
		info.Version != "0.8.3" || info.Name != "panda-connect" {
		t.Fatalf("info = %+v %v", info, err)
	}
	if _, err := routesapi.ParseFragment(info.OpenAPI); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"/dispatch/{device}/review", "/dispatch/{device}/start", "/jobs/{device}/thumbnail",
		"/jobs/plates"} {
		if !strings.Contains(string(info.OpenAPI), route) {
			t.Fatalf("missing route %s", route)
		}
	}
	if got := enabled(); got != `{"enabled":false}` {
		t.Fatalf("before configure: %s", got)
	}

	// The list of plates has no device in its path and is not taken for the route of one.
	raw := call(routesapi.MethodServe, routesapi.Request{Method: http.MethodGet, Path: "/jobs/plates",
		Principal: "user:observer", Headers: map[string][]string{"Accept": {"application/json"}}})
	var plates routesapi.Response
	if err := json.Unmarshal(raw, &plates); err != nil || plates.Status != http.StatusOK ||
		string(plates.Body) != `{"plates":[]}` {
		t.Fatalf("plates = %d %s %v", plates.Status, plates.Body, err)
	}

	settings := wirerpc.Settings{Config: json.RawMessage(`{"timeout":"2s","stale_after":"30s","live_camera":true}`)}
	call(wirerpc.MethodConfigure, settings)
	connect := func() connectorapi.Session {
		t.Helper()
		session, err := client.Connect(t.Context(), host, host.Done(), endpoint, bambu.X1CBaseline())
		if err != nil {
			t.Fatal(err)
		}
		waitState(t, session.State(), "/state")
		return session
	}
	session := connect()
	if caps, _ := session.Capabilities(); len(caps) != 1 {
		t.Fatalf("camera changed the capabilities: %v", caps)
	}
	if got := enabled(); got != `{"enabled":true}` {
		t.Fatalf("connected: %s", got)
	}
	if len(targets) != 0 {
		t.Fatal("camera opened without an explicit start")
	}
	if got := get("start=1", "user:other").Status; got != http.StatusForbidden || len(targets) != 0 {
		t.Fatalf("unauthorized start = %d", got)
	}

	play := func() string {
		t.Helper()
		var batch cameraBatch
		response := get("start=1", "user:observer")
		if err := json.Unmarshal(response.Body, &batch); err != nil || response.Status != http.StatusOK {
			t.Fatalf("start = %d %v", response.Status, err)
		}
		epoch := batch.Epoch
		for deadline := time.Now().Add(2 * time.Second); len(batch.Units) == 0; time.Sleep(10 * time.Millisecond) {
			response = get("epoch="+epoch+"&after=0", "user:observer")
			if err := json.Unmarshal(response.Body, &batch); err != nil || response.Status != http.StatusOK ||
				time.Now().After(deadline) {
				t.Fatalf("poll = %d %v", response.Status, err)
			}
		}
		if len(batch.Units[0].Data) != 512<<10 || !batch.Units[0].Key {
			t.Fatalf("unit of %d bytes", len(batch.Units[0].Data))
		}
		return epoch
	}
	stopped := func(what string) {
		t.Helper()
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not cancel the camera", what)
		}
	}
	epoch := play()
	if got := <-targets; got != (target{"127.0.0.1", options["camera_tls_fingerprint"], options["access_code_file"]}) {
		t.Fatalf("camera target = %+v", got)
	}

	// A new configuration retires the streams of the old one and keeps its MQTT sessions.
	call(wirerpc.MethodConfigure, settings)
	stopped("reconfiguration")
	if got := enabled(); got != `{"enabled":false}` {
		t.Fatalf("after reconfigure: %s", got)
	}
	if got := get("epoch="+epoch+"&after=0", "user:observer").Status; got != http.StatusConflict {
		t.Fatalf("old epoch after reconfigure = %d", got)
	}
	result, err := session.Do(t.Context(), connectorapi.Command{Verb: bambu.VerbSendStateInfo})
	if err != nil || !result.OK {
		t.Fatalf("MQTT after reconfigure: %+v %v", result, err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	// A new session never continues the stream of an old one.
	session = connect()
	if got := get("epoch="+epoch+"&after=0", "user:observer").Status; got != http.StatusConflict {
		t.Fatalf("old epoch after reconnect = %d", got)
	}
	if next := play(); next == epoch {
		t.Fatal("epoch reused")
	}
	<-targets
	printer.disconnect()
	stopped("disconnect")
	waitClosed(t, session.State())
	if got := enabled(); got != `{"enabled":false}` {
		t.Fatalf("after disconnect: %s", got)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	session = connect()
	play()
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	stopped("close")

	connect()
	play()
	call(wirerpc.MethodShutdown, nil)
	stopped("shutdown")
	if got := enabled(); got != `{"enabled":false}` {
		t.Fatalf("after shutdown: %s", got)
	}
}
