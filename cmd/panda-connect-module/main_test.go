package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/driverwire"
	"github.com/prusa3d/prusa-connect/sdk/extension"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/prusa3d/prusa-connect/sdk/manifest"
	"github.com/prusa3d/prusa-connect/sdk/wire"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
	"github.com/skaronator/panda-connect/internal/bambu"
	"gopkg.in/yaml.v3"
)

func TestModuleManifest(t *testing.T) {
	raw, err := os.ReadFile("module.yaml")
	if err != nil {
		t.Fatal(err)
	}
	held, err := manifest.Parse("module.yaml", raw, yaml.Unmarshal)
	if err != nil {
		t.Fatalf("manifest.Parse failed: %v", err)
	}
	if held.Name != bambu.X1CModuleName || held.Kind != manifest.KindDriver || held.Version != string(bambu.X1CModuleVersion) {
		t.Fatalf("unexpected identity: name=%q kind=%q version=%q", held.Name, held.Kind, held.Version)
	}
	if !held.Needs.Data || held.Needs.Database || len(held.Needs.Listen) != 0 {
		t.Fatalf("unexpected module needs: %+v", held.Needs)
	}
	if held.ContractMajor != wire.ProtocolMajor {
		t.Fatalf("contract_major = %d, want %d", held.ContractMajor, wire.ProtocolMajor)
	}
	if held.License != "AGPL-3.0-only" {
		t.Fatalf("license = %q, want AGPL-3.0-only", held.License)
	}
	if !slices.Contains(held.Platforms, "linux_arm64") {
		t.Fatalf("platforms = %v, want linux_arm64", held.Platforms)
	}
	if ns, err := extension.NamespaceOf("github.com/skaronator/panda-connect"); err != nil || ns.String() != "com.github.aux.skaronator.panda-connect" {
		t.Fatalf("namespace = %q, err=%v", ns, err)
	}
	// Core constraint must hold beta.4 and reject older releases without driverwire.
	constraint, err := manifest.ParseConstraint(held.Core)
	if err != nil {
		t.Fatalf("invalid require.core %q: %v", held.Core, err)
	}
	beta4, err := manifest.ParseRelease("0.1.0-beta.4")
	if err != nil || !constraint.HoldsCore(beta4) {
		t.Fatalf("require.core %q does not hold 0.1.0-beta.4 (err=%v)", held.Core, err)
	}
	beta3, err := manifest.ParseRelease("0.1.0-beta.3")
	if err != nil || constraint.HoldsCore(beta3) {
		t.Fatalf("require.core %q should reject 0.1.0-beta.3 (err=%v)", held.Core, err)
	}
	var caps []string
	for _, req := range held.Requires {
		if req.Capability != "" {
			caps = append(caps, req.Capability)
		}
	}
	wantCaps := []string{"access.check", "camera.accept", "device.get", "device.job_history", "device.jobs",
		"driver.capabilities", "driver.content", "driver.ended", "driver.progress", "driver.state"}
	if !reflect.DeepEqual(caps, wantCaps) {
		t.Fatalf("required capabilities = %v, want %v", caps, wantCaps)
	}
	if !slices.Equal(held.Permissions, []string{"operate"}) || !slices.Equal(held.Checks, []string{"observe"}) || len(held.Egress) != 0 || len(held.AllowedOrigins) != 0 {
		t.Fatalf("unexpected permissions=%v checks=%v egress=%v origins=%v", held.Permissions, held.Checks, held.Egress, held.AllowedOrigins)
	}
	wantUI := &manifest.UI{
		Entry:   "ui/index.js",
		Library: ">=0.1.0 <1.0.0",
		Contributes: manifest.Contributes{
			Pages: []manifest.Page{{Path: "files", Title: "Panda Connect", Icon: "printer"}},
			Sections: map[manifest.SlotName][]manifest.Section{
				manifest.SlotCameraView: {{ID: "x1c", Title: "X1 Carbon"}},
				manifest.SlotJobColumn:  {{ID: "panda-plate", Title: "Panda"}},
				manifest.SlotJobSection: {{ID: "panda-plate", Title: "Panda Connect"}},
			},
		},
	}
	if !reflect.DeepEqual(held.UI, wantUI) {
		t.Fatalf("ui = %+v, want %+v", held.UI, wantUI)
	}
	if held.Driver == nil {
		t.Fatal("missing driver block")
	}

	var dialect connectorapi.Dialect
	dec := json.NewDecoder(bytes.NewReader(held.Driver.Dialect))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&dialect); err != nil {
		t.Fatalf("strict decode driver.dialect: %v", err)
	}
	if err := connectorapi.ValidateDialect(dialect); err != nil {
		t.Fatalf("invalid driver.dialect: %v", err)
	}
	if !reflect.DeepEqual(dialect, bambu.X1CDialect()) {
		t.Fatalf("module.yaml dialect differs from bambu.X1CDialect()")
	}

	var baseline connectorapi.Set
	dec = json.NewDecoder(bytes.NewReader(held.Driver.Baseline))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&baseline); err != nil {
		t.Fatalf("strict decode driver.baseline: %v", err)
	}
	if len(baseline.Verbs()) != 7 || !baseline.Has(bambu.VerbSendStateInfo) ||
		!baseline.Has(connectorapi.VerbSendInfo) || !baseline.Has(connectorapi.VerbSendFileInfo) ||
		!baseline.Has(connectorapi.VerbFileUpload) {
		t.Fatalf("unexpected driver.baseline: %v", baseline)
	}
	const prefix = "core.command."
	for _, action := range []string{"pause_print", "resume_print", "stop_print"} {
		verb := connectorapi.Capability(prefix + action)
		if !baseline.Has(verb) {
			t.Fatalf("expected only job-bound %s", action)
		}
		args := map[string]string{"job_id": "task:123", "token": strings.Repeat("b", 32)}
		if action == "stop_print" {
			args["confirm"] = "stop"
		}
		if _, err := baseline.Validate(connectorapi.Command{Verb: verb, Args: args}); err != nil {
			t.Fatalf("%s: %v", verb, err)
		}
		for key, value := range args {
			delete(args, key)
			if _, err := baseline.Validate(connectorapi.Command{Verb: verb, Args: args}); err == nil {
				t.Fatalf("%s accepted without %s", verb, key)
			}
			args[key] = value
		}
	}
	if !reflect.DeepEqual(baseline, bambu.X1CBaseline()) {
		t.Fatalf("module.yaml baseline differs from bambu.X1CBaseline()")
	}

	wantOpts := []extension.Option{
		{Key: "timeout", Type: extension.OptionDuration, Default: bambu.DefaultTimeout.String()},
		{Key: "stale_after", Type: extension.OptionDuration, Default: "2m0s"},
		{Key: "read_only_storage", Type: extension.OptionBool, Default: "false"},
		{Key: "allow_uploads", Type: extension.OptionBool, Default: "false"},
		{Key: "allow_print_controls", Type: extension.OptionBool, Default: "false"},
		{Key: "allow_print_dispatch", Type: extension.OptionBool, Default: "false"},
		{Key: "live_camera", Type: extension.OptionBool, Default: "false"},
		{Key: "native_camera", Type: extension.OptionString, Default: ""},
	}
	if len(held.Options) != len(wantOpts) {
		t.Fatalf("options = %+v, want %d entries", held.Options, len(wantOpts))
	}
	for i, want := range wantOpts {
		got := held.Options[i]
		if got.Key != want.Key || got.Type != want.Type || got.Default != want.Default || got.Required {
			t.Fatalf("options[%d] = %+v, want key=%s type=%s default=%s optional", i, got, want.Key, want.Type, want.Default)
		}
	}
}

func TestModuleSubprocessEndToEnd(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "panda-connect-module")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	startChild := func(t *testing.T) (*exec.Cmd, *wirerpc.Conn, *driverwire.Client, *bytes.Buffer) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = stdin.Close()
			_ = stdout.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})

		reader := bufio.NewReader(stdout)
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read handshake: %v (stderr=%s)", err, stderr.String())
		}
		hs, err := wire.ParseHandshake(line)
		if err != nil {
			t.Fatalf("invalid handshake %q: %v", line, err)
		}
		if hs.Protocol != wire.ProtocolMajor || hs.Address != wire.StdioAddress {
			t.Fatalf("unexpected handshake: %+v", hs)
		}

		client := driverwire.NewClient()
		conn, err := wirerpc.NewConn(cmdPipe{r: reader, w: stdin}, wirerpc.Options{
			Role:    wirerpc.RoleHost,
			Methods: client.Handlers(),
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go func() { _ = conn.Serve(ctx) }()
		return cmd, conn, client, &stderr
	}

	cmd, conn, client, _ := startChild(t)

	rawInfo, err := conn.Call(t.Context(), wirerpc.MethodInfo, nil)
	if err != nil {
		t.Fatalf("plugin.info failed: %v", err)
	}
	var info wirerpc.Info
	if err := json.Unmarshal(rawInfo, &info); err != nil {
		t.Fatal(err)
	}
	if err := info.Validate(); err != nil {
		t.Fatal(err)
	}
	if info.Name != bambu.X1CModuleName || info.Version != bambu.X1CModuleVersion || !info.Answers(wirerpc.MethodConfigure) {
		t.Fatalf("unexpected plugin.info: %+v", info)
	}

	// Bad settings must fail configure.
	for _, bad := range []string{
		`{"allow_print_dispatch":true}`, `{"allow_print_dispatch":"true"}`, `{"read_only_storage":true,"allow_print_dispatch":true}`,
		`{"timeout":"bad"}`, `{"extra":1}`, `{"read_only_storage":"true"}`, `{"live_camera":1}`,
	} {
		_, err := conn.Call(t.Context(), wirerpc.MethodConfigure, wirerpc.Settings{Config: json.RawMessage(bad)})
		if err == nil {
			t.Fatalf("plugin.configure accepted %s", bad)
		}
	}
	// Opting in must not enable a neighboring firmware version.
	if _, err := conn.Call(t.Context(), wirerpc.MethodConfigure, wirerpc.Settings{
		Config: json.RawMessage(`{"timeout":"2s","stale_after":"10s","read_only_storage":true,"allow_print_dispatch":true}`),
		Grants: &wirerpc.Grants{Data: t.TempDir()},
	}); err != nil {
		t.Fatalf("plugin.configure failed: %v", err)
	}

	x1c := startFakeMQTT(t, "X1C-SUB-001", "x1c-version.synthetic.json", "x1c-running.synthetic.json")
	x1c.version = bytes.ReplaceAll(x1c.version, []byte("01.12.01.00"), []byte("01.12.01.01"))
	session, err := client.Connect(t.Context(), conn, conn.Done(), x1c.endpoint, bambu.X1CBaseline())
	if err != nil {
		t.Fatalf("wire connect failed: %v", err)
	}
	wantID := connectorapi.Identity{
		Vendor:   "Bambu Lab",
		Model:    "X1 Carbon",
		Serial:   "X1C-SUB-001",
		UnitUID:  "bambu:X1C-SUB-001",
		Firmware: connectorapi.NewFirmwareLabel("01.12.01.01"),
	}
	if session.Identity() != wantID {
		t.Fatalf("identity = %+v, want %+v", session.Identity(), wantID)
	}
	// The whole declared baseline was connected, yet the unverified firmware is granted no file reads.
	caps, _ := session.Capabilities()
	if len(caps) != 1 || !caps.Has(bambu.VerbSendStateInfo) {
		t.Fatalf("unexpected capabilities: %v", caps)
	}
	if _, ok := session.(connectorapi.Filesystem); ok {
		t.Fatal("subprocess session exposes Filesystem")
	}
	if _, ok := session.(connectorapi.Transfers); ok {
		t.Fatal("subprocess session exposes Transfers")
	}
	state := waitState(t, session.State(), "/state")
	if string(state["/state"]) != `"PRINTING"` || string(state[connectorapi.JobIDPath]) != `"task:2002"` {
		t.Fatalf("unexpected state: %s", state)
	}
	if res, err := session.Do(t.Context(), connectorapi.Command{Verb: bambu.VerbSendStateInfo}); err != nil || !res.OK {
		t.Fatalf("refresh failed: %+v %v", res, err)
	}
	for _, verb := range []connectorapi.Capability{bambu.VerbPausePrint, connectorapi.VerbSendInfo, connectorapi.VerbSendFileInfo} {
		if res, err := session.Do(t.Context(), connectorapi.Command{Verb: verb}); res.OK || !fault.HasCode(err, connectorapi.CapabilityNotSupported.Code()) {
			t.Fatalf("%s was not denied: %+v %v", verb, res, err)
		}
	}
	for _, call := range []struct {
		method wirerpc.Method
		params any
	}{
		{driverwire.MethodStorages, driverwire.SessionParams{Session: 1}},
		{driverwire.MethodList, driverwire.PathParams{Session: 1, Path: "sdcard"}},
		{driverwire.MethodCreateFolder, driverwire.PathParams{Session: 1, Path: "sdcard/dir"}},
		{driverwire.MethodDeleteFile, driverwire.PathParams{Session: 1, Path: "sdcard/a"}},
		{driverwire.MethodDeleteFolder, driverwire.PathParams{Session: 1, Path: "sdcard/dir"}},
		{driverwire.MethodSend, driverwire.SendParams{Session: 1, Upload: 1, Path: "sdcard/a", Size: 1}},
	} {
		_, err := conn.Call(t.Context(), call.method, call.params)
		var wireErr *wirerpc.Error
		if !errors.As(err, &wireErr) || wireErr.Code != driverwire.CodeNotSupported {
			t.Fatalf("%s returned %v, want CodeNotSupported", call.method, err)
		}
	}

	// Hostile option and H3C model must both fail closed.
	hostileOpts := map[string]string{}
	for k, v := range x1c.endpoint.Options {
		hostileOpts[k] = v
	}
	hostileOpts["allow_uploads"] = "true"
	if s, err := client.Connect(t.Context(), conn, conn.Done(), connectorapi.Endpoint{
		Address: x1c.endpoint.Address,
		Options: hostileOpts,
	}, bambu.X1CBaseline()); s != nil || !fault.HasCode(err, bambu.InvalidConfig.Code()) {
		t.Fatalf("hostile option was not denied: s=%v err=%v", s, err)
	}
	h3c := startFakeMQTT(t, "H3C-SUB-001", "h3c-version.json", "h3c-running.json")
	if s, err := client.Connect(t.Context(), conn, conn.Done(), h3c.endpoint, bambu.X1CBaseline()); s != nil || !fault.HasCode(err, bambu.DeviceUnreachable.Code()) {
		t.Fatalf("H3C model was not denied: s=%v err=%v", s, err)
	}
	if h3c.requests.Load() != 1 {
		t.Fatalf("H3C received %d requests, want 1", h3c.requests.Load())
	}

	// Disconnect closes state channel; redial on the same process preserves identity and job ID.
	x1c.disconnect()
	waitClosed(t, session.State())
	_ = session.Close()

	session2, err := client.Connect(t.Context(), conn, conn.Done(), x1c.endpoint, bambu.X1CBaseline())
	if err != nil {
		t.Fatalf("redial failed: %v", err)
	}
	if session2.Identity() != wantID {
		t.Fatalf("identity changed on redial: %+v", session2.Identity())
	}
	state2 := waitState(t, session2.State(), "/state")
	if string(state2[connectorapi.JobIDPath]) != `"task:2002"` {
		t.Fatalf("job id changed on redial: %s", state2)
	}

	// The same opt-in now grants just the read interface on the exact probed firmware. No FTPS request is needed.
	verified := startFakeMQTT(t, "X1C-SUB-001", "x1c-version.synthetic.json", "x1c-running.synthetic.json")
	eligible, err := client.Connect(t.Context(), conn, conn.Done(), verified.endpoint, bambu.X1CBaseline())
	if err != nil {
		t.Fatalf("eligible wire connect failed: %v", err)
	}
	if _, ok := eligible.(connectorapi.Filesystem); !ok {
		t.Fatal("eligible subprocess session lacks Filesystem")
	}
	if _, ok := eligible.(connectorapi.FileManager); ok {
		t.Fatal("eligible subprocess session exposes FileManager")
	}
	if _, ok := eligible.(connectorapi.Transfers); ok {
		t.Fatal("eligible subprocess session exposes Transfers")
	}
	if err := eligible.Close(); err != nil {
		t.Fatal(err)
	}

	// Clean shutdown closes child session and exits cleanly.
	if _, err := conn.Call(t.Context(), wirerpc.MethodShutdown, nil); err != nil {
		t.Fatalf("plugin.shutdown failed: %v", err)
	}
	_ = conn.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child did not exit cleanly: %v", err)
	}

	// Killing the child process ends an active session on the host.
	cmd2, conn2, client2, _ := startChild(t)
	if _, err := conn2.Call(t.Context(), wirerpc.MethodConfigure, wirerpc.Settings{
		Config: json.RawMessage(`{"timeout":"2s","stale_after":"10s"}`),
	}); err != nil {
		t.Fatalf("second plugin.configure failed: %v", err)
	}
	killedSession, err := client2.Connect(t.Context(), conn2, conn2.Done(), verified.endpoint, bambu.X1CBaseline())
	if err != nil {
		t.Fatalf("second wire connect failed: %v", err)
	}
	if caps, _ := killedSession.Capabilities(); len(caps) != 1 || !caps.Has(bambu.VerbSendStateInfo) {
		t.Fatalf("storage is off by default, got capabilities %v", caps)
	}
	if _, ok := killedSession.(connectorapi.Filesystem); ok {
		t.Fatal("session with storage off exposes Filesystem")
	}
	_ = waitState(t, killedSession.State(), "/state")
	if err := cmd2.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, killedSession.State())
}

type cmdPipe struct {
	r io.Reader
	w io.WriteCloser
}

func (p cmdPipe) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p cmdPipe) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p cmdPipe) Close() error                { return p.w.Close() }

func waitState(t *testing.T, stream <-chan connectorapi.StatePatch, path string) map[string]json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	values := map[string]json.RawMessage{}
	for {
		select {
		case patch, open := <-stream:
			if !open {
				t.Fatalf("state stream closed before %s", path)
			}
			values[patch.Path] = patch.Value
			if patch.Path == path {
				return values
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", path)
		}
	}
}

func waitClosed(t *testing.T, stream <-chan connectorapi.StatePatch) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		select {
		case _, open := <-stream:
			if !open {
				return
			}
		case <-ctx.Done():
			t.Fatal("state stream did not close")
		}
	}
}

type fakeMQTT struct {
	listener    net.Listener
	mu          sync.Mutex
	connections map[net.Conn]bool
	wg          sync.WaitGroup
	endpoint    connectorapi.Endpoint
	serial      string
	version     []byte
	report      []byte
	requests    atomic.Uint64
}

func startFakeMQTT(t *testing.T, serial, versionFile, reportFile string) *fakeMQTT {
	t.Helper()
	srv := httptest.NewTLSServer(nil)
	cert := srv.TLS.Certificates[0]
	srv.Close()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	version, err := os.ReadFile(filepath.Join("..", "..", "testdata", versionFile))
	if err != nil {
		t.Fatal(err)
	}
	version = bytes.ReplaceAll(version, []byte("X1C-TEST-001"), []byte(serial))
	version = bytes.ReplaceAll(version, []byte("H3C-TEST-001"), []byte(serial))
	report, err := os.ReadFile(filepath.Join("..", "..", "testdata", reportFile))
	if err != nil {
		t.Fatal(err)
	}
	codeFile := filepath.Join(t.TempDir(), "access_code")
	if err := os.WriteFile(codeFile, []byte("test-code\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cert.Certificate[0])
	f := &fakeMQTT{
		listener:    listener,
		connections: map[net.Conn]bool{},
		serial:      serial,
		version:     version,
		report:      report,
		endpoint: connectorapi.Endpoint{
			Address: listener.Addr().String(),
			Options: map[string]string{
				"serial":           serial,
				"access_code_file": codeFile,
				"tls_fingerprint":  hex.EncodeToString(sum[:]),
			},
		},
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.connections[conn] = true
			f.mu.Unlock()
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				defer conn.Close()
				f.serve(t, conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		f.disconnect()
		f.wg.Wait()
	})
	return f
}

func (f *fakeMQTT) disconnect() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c := range f.connections {
		_ = c.Close()
	}
}

func (f *fakeMQTT) serve(t *testing.T, c net.Conn) {
	var writeMu sync.Mutex
	send := func(header byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		frame := []byte{header}
		for n := len(payload); ; {
			digit := byte(n % 128)
			n /= 128
			if n != 0 {
				digit |= 128
			}
			frame = append(frame, digit)
			if n == 0 {
				break
			}
		}
		_, err := c.Write(append(frame, payload...))
		return err
	}
	r := bufio.NewReader(c)
	for {
		header, err := r.ReadByte()
		if err != nil {
			return
		}
		n, factor := 0, 1
		for range 4 {
			digit, err := r.ReadByte()
			if err != nil {
				return
			}
			n += int(digit&127) * factor
			factor *= 128
			if digit&128 == 0 {
				break
			}
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return
		}
		switch header >> 4 {
		case 1:
			_ = send(0x20, []byte{0, 0})
		case 8:
			_ = send(0x90, append(append([]byte{}, payload[:2]...), 0))
		case 3:
			if len(payload) < 2 {
				return
			}
			topicLen := int(binary.BigEndian.Uint16(payload[:2]))
			if len(payload) < topicLen+2 {
				return
			}
			body := payload[topicLen+2:]
			var req map[string]struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(body, &req) != nil {
				return
			}
			f.requests.Add(1)
			var frame []byte
			if info, ok := req["info"]; ok && info.Command == "get_version" {
				frame = f.version
			} else if push, ok := req["pushing"]; ok && push.Command == "pushall" {
				frame = f.report
			} else {
				t.Errorf("unexpected MQTT request: %s", body)
				return
			}
			topic := "device/" + f.serial + "/report"
			msg := append(append([]byte{byte(len(topic) >> 8), byte(len(topic))}, topic...), frame...)
			_ = send(0x30, msg)
		case 12:
			_ = send(0xd0, nil)
		case 14:
			return
		default:
			if !errors.Is(err, io.EOF) {
				return
			}
		}
	}
}
