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
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skaronator/panda-connect/internal/mqttwire"
)

type fakeProbePrinter struct {
	listener    net.Listener
	serial      string
	accessCode  string
	fingerprint string
	codeFile    string

	mu            sync.Mutex
	connections   map[*fakeProbeConn]bool
	commands      []string
	unexpectedErr []string
	preVersion    [][]byte
	version       []byte
	postVersion   [][]byte // sent after the version reply, before any pushall
	statusFrames  [][]byte
	otherFrames   [][]byte
	sendRetained  []byte
	wrongTopic    []byte
	wg            sync.WaitGroup
}

type fakeProbeConn struct {
	net.Conn
	writeMu sync.Mutex
}

func startFakeProbePrinter(t *testing.T, serial, accessCode string) *fakeProbePrinter {
	t.Helper()
	certServer := httptest.NewTLSServer(nil)
	cert := certServer.TLS.Certificates[0]
	certServer.Close()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cert.Certificate[0])
	codeFile := filepath.Join(t.TempDir(), "access_code")
	if err := os.WriteFile(codeFile, []byte(accessCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &fakeProbePrinter{
		listener:    listener,
		serial:      serial,
		accessCode:  accessCode,
		fingerprint: hex.EncodeToString(sum[:]),
		codeFile:    codeFile,
		connections: make(map[*fakeProbeConn]bool),
		version:     []byte(fmt.Sprintf(`{"info":{"command":"get_version","sequence_id":"1","module":[{"name":"ota","product_name":"Bambu Lab Fictional-99","sn":%q,"sw_ver":"01.08.02.00"},{"name":"ams","product_name":"AMS","sn":"AMS-SYNTH-001","sw_ver":"00.00.06.44"}]}}`, serial)),
		statusFrames: [][]byte{
			[]byte(`{"print":{"command":"push_status","msg":0,"gcode_state":"IDLE","bed_temper":24.5,"ams":{"ams":[{"id":"0","tray":[]}]},"custom_field":"keep-me"}}`),
		},
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			c := &fakeProbeConn{Conn: conn}
			p.mu.Lock()
			p.connections[c] = true
			p.mu.Unlock()
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				defer conn.Close()
				p.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		p.mu.Lock()
		for c := range p.connections {
			_ = c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
	return p
}

func (p *fakeProbePrinter) address() string {
	return p.listener.Addr().String()
}

func (p *fakeProbePrinter) recordedCommands() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.commands...)
}

func (p *fakeProbePrinter) unexpected() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.unexpectedErr...)
}

func (p *fakeProbePrinter) serve(c *fakeProbeConn) {
	r := bufio.NewReader(c)
	for {
		header, payload, err := readFakePacket(r)
		if err != nil {
			return
		}
		switch header >> 4 {
		case 1:
			if len(payload) < 10 {
				return
			}
			_, rem, err := readMQTTString(payload[10:])
			if err != nil {
				return
			}
			user, rem, err := readMQTTString(rem)
			if err != nil {
				return
			}
			pass, _, err := readMQTTString(rem)
			if err != nil || user != "bblp" || pass != p.accessCode {
				_ = c.send(0x20, []byte{0, 4})
				return
			}
			if c.send(0x20, []byte{0, 0}) != nil {
				return
			}
		case 8:
			if len(payload) < 2 {
				return
			}
			if c.send(0x90, append(append([]byte{}, payload[:2]...), 0)) != nil {
				return
			}
		case 3:
			topic, body, err := readMQTTString(payload)
			if err != nil {
				return
			}
			if topic != "device/"+p.serial+"/request" {
				p.mu.Lock()
				p.unexpectedErr = append(p.unexpectedErr, "unexpected request topic: "+topic)
				p.mu.Unlock()
				return
			}
			var command map[string]struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal(body, &command); err != nil {
				p.mu.Lock()
				p.unexpectedErr = append(p.unexpectedErr, "malformed request JSON")
				p.mu.Unlock()
				return
			}
			if info, ok := command["info"]; ok && info.Command == "get_version" {
				p.mu.Lock()
				p.commands = append(p.commands, "info.get_version")
				pre := append([][]byte(nil), p.preVersion...)
				ver := append([]byte(nil), p.version...)
				post := append([][]byte(nil), p.postVersion...)
				retained := append([]byte(nil), p.sendRetained...)
				wrong := append([]byte(nil), p.wrongTopic...)
				p.mu.Unlock()
				for _, frame := range pre {
					_ = p.publish(c, "device/"+p.serial+"/report", false, frame)
				}
				if len(retained) > 0 {
					_ = p.publish(c, "device/"+p.serial+"/report", true, retained)
				}
				if len(wrong) > 0 {
					_ = p.publish(c, "device/OTHER/report", false, wrong)
				}
				if len(ver) > 0 {
					_ = p.publish(c, "device/"+p.serial+"/report", false, ver)
				}
				for _, frame := range post {
					_ = p.publish(c, "device/"+p.serial+"/report", false, frame)
				}
			} else if push, ok := command["pushing"]; ok && push.Command == "pushall" {
				p.mu.Lock()
				p.commands = append(p.commands, "pushing.pushall")
				status := append([][]byte(nil), p.statusFrames...)
				other := append([][]byte(nil), p.otherFrames...)
				p.mu.Unlock()
				for _, frame := range status {
					_ = p.publish(c, "device/"+p.serial+"/report", false, frame)
				}
				for _, frame := range other {
					_ = p.publish(c, "device/"+p.serial+"/report", false, frame)
				}
			} else {
				p.mu.Lock()
				p.commands = append(p.commands, string(body))
				p.unexpectedErr = append(p.unexpectedErr, "unexpected command outside get_version/pushall")
				p.mu.Unlock()
				return
			}
		case 12:
			_ = c.send(0xd0, nil)
		case 14:
			return
		default:
			p.mu.Lock()
			p.unexpectedErr = append(p.unexpectedErr, fmt.Sprintf("unexpected MQTT packet type %d", header>>4))
			p.mu.Unlock()
			return
		}
	}
}

func (p *fakeProbePrinter) publish(c *fakeProbeConn, topic string, retained bool, frame []byte) error {
	header := byte(0x30)
	if retained {
		header |= 0x01
	}
	payload := append([]byte{byte(len(topic) >> 8), byte(len(topic))}, topic...)
	payload = append(payload, frame...)
	return c.send(header, payload)
}

func (c *fakeProbeConn) send(header byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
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

func readFakePacket(r *bufio.Reader) (byte, []byte, error) {
	header, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	n, factor := 0, 1
	for i := 0; i < 4; i++ {
		digit, err := r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		n += int(digit&127) * factor
		factor *= 128
		if n > 2<<20 {
			return 0, nil, fmt.Errorf("packet too large")
		}
		if digit&128 == 0 {
			body := make([]byte, n)
			_, err = io.ReadFull(r, body)
			return header, body, err
		}
	}
	return 0, nil, fmt.Errorf("invalid length")
}

func readMQTTString(payload []byte) (string, []byte, error) {
	if len(payload) < 2 {
		return "", nil, io.ErrUnexpectedEOF
	}
	n := int(binary.BigEndian.Uint16(payload[:2]))
	if len(payload) < n+2 {
		return "", nil, io.ErrUnexpectedEOF
	}
	return string(payload[2 : n+2]), payload[n+2:], nil
}

func initTempGitRepo(t *testing.T, gitignore string) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "-C", dir, "init", "-q")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gitignore), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func readJSONLLines(t *testing.T, path string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		t.Fatalf("capture file does not end with newline: %q", data)
	}
	rawLines := bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
	for i, line := range rawLines {
		if !json.Valid(line) {
			t.Fatalf("line %d is not valid JSON: %s", i+1, line)
		}
	}
	return rawLines
}

func TestCaptureUnknownProductAndSummarySafety(t *testing.T) {
	for _, product := range []string{"Bambu Lab Fictional-99", "Bambu Lab Mystery-99"} {
		t.Run(product, func(t *testing.T) {
			const serial = "X1C-SYNTH-001"
			const secretCode = "super-secret-code-123"
			p := startFakeProbePrinter(t, serial, secretCode)
			p.version = []byte(fmt.Sprintf(`{"info":{"command":"get_version","module":[{"name":"ota","product_name":%q,"sn":%q,"sw_ver":"01.08.02.00"},{"name":"ams","product_name":"AMS","sn":"AMS-001","sw_ver":"00.00.06.44"}]}}`, product, serial))
			p.preVersion = [][]byte{[]byte(`{"print":{"command":"push_status","msg":0,"pre_identity":true}}`)}
			p.sendRetained = []byte(`{"print":{"command":"push_status","retained":true}}`)
			p.wrongTopic = []byte(`{"print":{"command":"push_status","wrong_topic":true}}`)
			p.statusFrames = [][]byte{[]byte(`{"print":{"command":"push_status","msg":0,"gcode_file":"secret-job.3mf","gcode_state":"IDLE","ams":{"ams":[{"id":"0"}]},"extra":123}}`)}
			p.otherFrames = [][]byte{[]byte(`{"system":{"command":"get_access_code"}}`)}

			repo := initTempGitRepo(t, "/.secrets/\n")
			capturePath := filepath.Join(repo, ".secrets", "x1c.jsonl")

			var stdout bytes.Buffer
			err := runCapture(t.Context(), captureOptions{
				address:          p.address(),
				serial:           serial,
				codeFile:         p.codeFile,
				pin:              p.fingerprint,
				duration:         150 * time.Millisecond,
				captureFile:      capturePath,
				maxBytes:         defaultCaptureMaxBytes,
				handshakeTimeout: 2 * time.Second,
			}, &stdout)
			if err != nil {
				t.Fatalf("runCapture failed: %v", err)
			}
			if cmds := p.recordedCommands(); len(cmds) != 2 || cmds[0] != "info.get_version" || cmds[1] != "pushing.pushall" {
				t.Fatalf("unexpected commands: %v", cmds)
			}
			if errs := p.unexpected(); len(errs) != 0 {
				t.Fatalf("unexpected printer protocol events: %v", errs)
			}

			dirInfo, err := os.Stat(filepath.Dir(capturePath))
			if err != nil {
				t.Fatal(err)
			}
			if dirInfo.Mode().Perm() != 0o700 {
				t.Fatalf(".secrets mode = %o, want 0700", dirInfo.Mode().Perm())
			}
			fileInfo, err := os.Stat(capturePath)
			if err != nil {
				t.Fatal(err)
			}
			if fileInfo.Mode().Perm() != 0o600 {
				t.Fatalf("capture file mode = %o, want 0600", fileInfo.Mode().Perm())
			}

			lines := readJSONLLines(t, capturePath)
			if len(lines) != 4 {
				t.Fatalf("got %d lines, want 4: %q", len(lines), lines)
			}
			var meta captureMetaRecord
			if err := json.Unmarshal(lines[0], &meta); err != nil {
				t.Fatal(err)
			}
			if meta.Type != "meta" || meta.SchemaVersion != 1 || meta.ProductName != product || meta.Firmware != "01.08.02.00" || !meta.SerialVerified {
				t.Fatalf("unexpected meta record: %+v", meta)
			}
			var rec1, rec2, rec3 captureFrameRecord
			if err := json.Unmarshal(lines[1], &rec1); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(lines[2], &rec2); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(lines[3], &rec3); err != nil {
				t.Fatal(err)
			}
			if rec1.Seq != 1 || rec1.Kind != "get_version" || rec2.Seq != 2 || rec2.Kind != "status" || rec3.Seq != 3 || rec3.Kind != "other" {
				t.Fatalf("unexpected frame metadata: %+v %+v %+v", rec1, rec2, rec3)
			}
			if !bytes.Contains(rec2.Payload, []byte(`"extra":123`)) || bytes.Contains(bytes.Join(lines, nil), []byte("pre_identity")) ||
				bytes.Contains(bytes.Join(lines, nil), []byte("retained")) || bytes.Contains(bytes.Join(lines, nil), []byte("wrong_topic")) {
				t.Fatalf("unexpected captured payload content: %s", bytes.Join(lines, []byte("\n")))
			}

			var summary captureSummary
			if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
				t.Fatalf("decode summary: %v (%q)", err, stdout.String())
			}
			if !summary.SerialVerified || summary.Frames != 3 || summary.VersionFrames != 1 || summary.StatusFrames != 1 ||
				summary.OtherFrames != 1 || summary.Bytes != fileInfo.Size() || summary.StopReason != "duration" {
				t.Fatalf("unexpected summary: %+v (file size %d)", summary, fileInfo.Size())
			}
			summaryText := stdout.String()
			for _, forbidden := range []string{secretCode, serial, product, "01.08.02.00", "secret-job.3mf", "AMS-001"} {
				if strings.Contains(summaryText, forbidden) {
					t.Fatalf("summary leaked %q: %s", forbidden, summaryText)
				}
			}
		})
	}
}

func TestDefaultProbeStillRejectsUnknownProduct(t *testing.T) {
	p := startFakeProbePrinter(t, "X1C-SYNTH-002", "test-access-code")
	err := probe(t.Context(), p.address(), p.serial, p.codeFile, p.fingerprint, 100*time.Millisecond)
	if err == nil {
		t.Fatal("default probe accepted unknown product name")
	}
	if cmds := p.recordedCommands(); len(cmds) != 1 || cmds[0] != "info.get_version" {
		t.Fatalf("default probe sent unexpected commands: %v", cmds)
	}
}

func TestCaptureSerialMismatchAndAmbiguousOTA(t *testing.T) {
	cases := []struct {
		name    string
		version string
	}{
		{
			name:    "serial mismatch",
			version: `{"info":{"command":"get_version","module":[{"name":"ota","product_name":"Bambu Lab Fictional-99","sn":"WRONG-SERIAL","sw_ver":"01.08.02.00"}]}}`,
		},
		{
			name:    "multiple ota modules",
			version: `{"info":{"command":"get_version","module":[{"name":"ota","product_name":"Bambu Lab Fictional-99","sn":"X1C-SYNTH-003","sw_ver":"01.08.02.00"},{"name":"ota","product_name":"Bambu Lab H3C","sn":"X1C-SYNTH-003","sw_ver":"01.00.00.00"}]}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startFakeProbePrinter(t, "X1C-SYNTH-003", "test-access-code")
			p.version = []byte(tc.version)
			repo := initTempGitRepo(t, "/.secrets/\n")
			capturePath := filepath.Join(repo, ".secrets", "cap.jsonl")
			var stdout bytes.Buffer
			err := runCapture(t.Context(), captureOptions{
				address:          p.address(),
				serial:           p.serial,
				codeFile:         p.codeFile,
				pin:              p.fingerprint,
				duration:         100 * time.Millisecond,
				captureFile:      capturePath,
				maxBytes:         defaultCaptureMaxBytes,
				handshakeTimeout: 2 * time.Second,
			}, &stdout)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if cmds := p.recordedCommands(); len(cmds) != 1 || cmds[0] != "info.get_version" {
				t.Fatalf("expected only info.get_version, got %v", cmds)
			}
			if _, statErr := os.Stat(capturePath); !os.IsNotExist(statErr) {
				t.Fatalf("capture file should not remain after %s (stat err=%v)", tc.name, statErr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("expected no stdout on failure, got %q", stdout.String())
			}
		})
	}
}

func TestCaptureTLSPinAndCredentialSafety(t *testing.T) {
	t.Run("missing pin", func(t *testing.T) {
		p := startFakeProbePrinter(t, "X1C-SYNTH-004", "secret-pin-test")
		repo := initTempGitRepo(t, "/.secrets/\n")
		capturePath := filepath.Join(repo, ".secrets", "cap.jsonl")
		err := runCapture(t.Context(), captureOptions{
			address:     p.address(),
			serial:      p.serial,
			codeFile:    p.codeFile,
			duration:    100 * time.Millisecond,
			captureFile: capturePath,
			maxBytes:    defaultCaptureMaxBytes,
		}, io.Discard)
		if err == nil {
			t.Fatal("accepted missing TLS fingerprint")
		}
		if _, statErr := os.Stat(capturePath); !os.IsNotExist(statErr) {
			t.Fatalf("capture file created on missing pin")
		}
		if len(p.recordedCommands()) != 0 {
			t.Fatalf("sent commands without TLS pin")
		}
	})
	t.Run("pin mismatch", func(t *testing.T) {
		p := startFakeProbePrinter(t, "X1C-SYNTH-004", "secret-pin-test")
		repo := initTempGitRepo(t, "/.secrets/\n")
		capturePath := filepath.Join(repo, ".secrets", "cap.jsonl")
		err := runCapture(t.Context(), captureOptions{
			address:          p.address(),
			serial:           p.serial,
			codeFile:         p.codeFile,
			pin:              strings.Repeat("0", 64),
			duration:         100 * time.Millisecond,
			captureFile:      capturePath,
			maxBytes:         defaultCaptureMaxBytes,
			handshakeTimeout: 2 * time.Second,
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "certificate") {
			t.Fatalf("expected certificate pin error, got %v", err)
		}
		if _, statErr := os.Stat(capturePath); !os.IsNotExist(statErr) {
			t.Fatalf("capture file created on pin mismatch")
		}
		if len(p.recordedCommands()) != 0 {
			t.Fatalf("sent commands on pin mismatch")
		}
	})
	t.Run("wrong password does not leak", func(t *testing.T) {
		const wrongCode = "never-log-this-password-987"
		p := startFakeProbePrinter(t, "X1C-SYNTH-004", "real-password")
		badFile := filepath.Join(t.TempDir(), "bad_code")
		if err := os.WriteFile(badFile, []byte(wrongCode+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		repo := initTempGitRepo(t, "/.secrets/\n")
		capturePath := filepath.Join(repo, ".secrets", "cap.jsonl")
		var stdout bytes.Buffer
		err := runCapture(t.Context(), captureOptions{
			address:          p.address(),
			serial:           p.serial,
			codeFile:         badFile,
			pin:              p.fingerprint,
			duration:         100 * time.Millisecond,
			captureFile:      capturePath,
			maxBytes:         defaultCaptureMaxBytes,
			handshakeTimeout: 2 * time.Second,
		}, &stdout)
		if err == nil {
			t.Fatal("accepted wrong password")
		}
		if strings.Contains(err.Error(), wrongCode) || strings.Contains(stdout.String(), wrongCode) {
			t.Fatalf("leaked password in output/error")
		}
		if _, statErr := os.Stat(capturePath); !os.IsNotExist(statErr) {
			t.Fatalf("capture file should not remain on auth failure")
		}
	})
	t.Run("secret canary in printer fields stays off stdout and errors", func(t *testing.T) {
		const canary = "canary-access-code-456"
		p := startFakeProbePrinter(t, "X1C-SYNTH-004", canary)
		p.version = []byte(fmt.Sprintf(`{"info":{"command":"get_version","module":[{"name":"ota","product_name":%q,"sn":%q,"sw_ver":%q}]}}`, canary, p.serial, canary))
		p.statusFrames = [][]byte{[]byte(fmt.Sprintf(`{"print":{"command":"push_status","gcode_file":%q}}`, canary))}
		repo := initTempGitRepo(t, "/.secrets/\n")
		capturePath := filepath.Join(repo, ".secrets", "cap.jsonl")
		var stdout bytes.Buffer
		err := runCapture(t.Context(), captureOptions{
			address:          p.address(),
			serial:           p.serial,
			codeFile:         p.codeFile,
			pin:              p.fingerprint,
			duration:         100 * time.Millisecond,
			captureFile:      capturePath,
			maxBytes:         defaultCaptureMaxBytes,
			handshakeTimeout: 2 * time.Second,
		}, &stdout)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(stdout.String(), canary) || strings.Contains(stdout.String(), p.serial) {
			t.Fatalf("stdout leaked canary or serial: %s", stdout.String())
		}
	})
}

func TestCaptureReadOnlyAllowlistGuard(t *testing.T) {
	for _, tc := range [][2]string{
		{"print", "pause"},
		{"print", "stop"},
		{"print", "gcode_line"},
		{"pushing", "stop"},
		{"info", "other"},
	} {
		if err := publishReadOnlyCommand(t.Context(), nil, "X1C-SYNTH", nil, tc[0], tc[1]); err == nil {
			t.Fatalf("allowlist accepted %s.%s", tc[0], tc[1])
		}
	}
}

func TestCaptureBoundsAndFrameValidation(t *testing.T) {
	p := startFakeProbePrinter(t, "X1C-SYNTH-005", "test-access-code")
	repo := initTempGitRepo(t, "/.secrets/\n")

	for _, tc := range []struct {
		name     string
		duration time.Duration
		maxBytes int64
	}{
		{"zero duration", 0, defaultCaptureMaxBytes},
		{"negative duration", -time.Second, defaultCaptureMaxBytes},
		{"duration too large", maxCaptureDuration + time.Second, defaultCaptureMaxBytes},
		{"zero max bytes", time.Second, 0},
		{"max bytes too large", time.Second, maxCaptureBytesLimit + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capturePath := filepath.Join(repo, ".secrets", strings.ReplaceAll(tc.name, " ", "_")+".jsonl")
			err := runCapture(t.Context(), captureOptions{
				address:     p.address(),
				serial:      p.serial,
				codeFile:    p.codeFile,
				pin:         p.fingerprint,
				duration:    tc.duration,
				captureFile: capturePath,
				maxBytes:    tc.maxBytes,
			}, io.Discard)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if _, statErr := os.Stat(capturePath); !os.IsNotExist(statErr) {
				t.Fatalf("capture file created for invalid bound %s", tc.name)
			}
		})
	}

	t.Run("size limit too small for identity removes file", func(t *testing.T) {
		capturePath := filepath.Join(repo, ".secrets", "too-small.jsonl")
		err := runCapture(t.Context(), captureOptions{
			address:          p.address(),
			serial:           p.serial,
			codeFile:         p.codeFile,
			pin:              p.fingerprint,
			duration:         100 * time.Millisecond,
			captureFile:      capturePath,
			maxBytes:         64,
			handshakeTimeout: 2 * time.Second,
		}, io.Discard)
		if err == nil {
			t.Fatal("expected size limit error")
		}
		if _, statErr := os.Stat(capturePath); !os.IsNotExist(statErr) {
			t.Fatalf("capture file should be removed when identity cannot fit")
		}
	})

	t.Run("size limit stops cleanly within bound", func(t *testing.T) {
		p.statusFrames = [][]byte{
			[]byte(`{"print":{"command":"push_status","seq":1,"pad":"` + strings.Repeat("a", 120) + `"}}`),
			[]byte(`{"print":{"command":"push_status","seq":2,"pad":"` + strings.Repeat("b", 120) + `"}}`),
			[]byte(`{"print":{"command":"push_status","seq":3,"pad":"` + strings.Repeat("c", 120) + `"}}`),
		}
		capturePath := filepath.Join(repo, ".secrets", "bounded.jsonl")
		const limit int64 = 900
		var stdout bytes.Buffer
		err := runCapture(t.Context(), captureOptions{
			address:          p.address(),
			serial:           p.serial,
			codeFile:         p.codeFile,
			pin:              p.fingerprint,
			duration:         500 * time.Millisecond,
			captureFile:      capturePath,
			maxBytes:         limit,
			handshakeTimeout: 2 * time.Second,
		}, &stdout)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		info, err := os.Stat(capturePath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > limit {
			t.Fatalf("file size %d exceeds limit %d", info.Size(), limit)
		}
		var summary captureSummary
		if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
			t.Fatal(err)
		}
		if summary.StopReason != "size_limit" || summary.Bytes != info.Size() {
			t.Fatalf("unexpected summary: %+v (file size %d)", summary, info.Size())
		}
		readJSONLLines(t, capturePath)
	})

	t.Run("malformed json after identity is refused without recording", func(t *testing.T) {
		p.statusFrames = [][]byte{
			[]byte(`{"print":{"command":"push_status","ok":true}}`),
			[]byte(`{not-json`),
		}
		capturePath := filepath.Join(repo, ".secrets", "malformed.jsonl")
		err := runCapture(t.Context(), captureOptions{
			address:          p.address(),
			serial:           p.serial,
			codeFile:         p.codeFile,
			pin:              p.fingerprint,
			duration:         200 * time.Millisecond,
			captureFile:      capturePath,
			maxBytes:         defaultCaptureMaxBytes,
			handshakeTimeout: 2 * time.Second,
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("expected malformed JSON error, got %v", err)
		}
		lines := readJSONLLines(t, capturePath)
		if len(lines) != 3 {
			t.Fatalf("expected meta + get_version + 1 valid status frame, got %d lines", len(lines))
		}
	})

	t.Run("oversized payload is refused", func(t *testing.T) {
		p.statusFrames = [][]byte{
			[]byte(`{"print":{"command":"push_status","pad":"` + strings.Repeat("x", mqttwire.MaxPayloadBytes+1024) + `"}}`),
		}
		capturePath := filepath.Join(repo, ".secrets", "oversized.jsonl")
		err := runCapture(t.Context(), captureOptions{
			address:          p.address(),
			serial:           p.serial,
			codeFile:         p.codeFile,
			pin:              p.fingerprint,
			duration:         200 * time.Millisecond,
			captureFile:      capturePath,
			maxBytes:         defaultCaptureMaxBytes,
			handshakeTimeout: 2 * time.Second,
		}, io.Discard)
		if err == nil {
			t.Fatal("expected error for oversized MQTT payload")
		}
		lines := readJSONLLines(t, capturePath)
		if len(lines) != 2 {
			t.Fatalf("oversized frame should not be written; got %d lines", len(lines))
		}
	})
}

func TestCaptureOutputPathValidation(t *testing.T) {
	t.Run("ignored .secrets created with private modes", func(t *testing.T) {
		repo := initTempGitRepo(t, "/.secrets/\n")
		path := filepath.Join(repo, ".secrets", "cap.jsonl")
		w, err := openCaptureFile(path, 1024)
		if err != nil {
			t.Fatalf("expected ignored .secrets path to succeed: %v", err)
		}
		w.keep = true
		if err := w.close(); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Dir(path)); err != nil {
			t.Fatal(err)
		} else if info.Mode().Perm() != 0o700 {
			t.Fatalf(".secrets mode = %o, want 0700", info.Mode().Perm())
		}
		if info, err := os.Stat(path); err != nil {
			t.Fatal(err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("file mode = %o, want 0600", info.Mode().Perm())
		}
	})

	t.Run("unignored nested .secrets in git repo rejected", func(t *testing.T) {
		repo := initTempGitRepo(t, "/.secrets/\n")
		sub := filepath.Join(repo, "sub")
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if w, err := openCaptureFile(filepath.Join(sub, ".secrets", "cap.jsonl"), 1024); err == nil {
			_ = w.close()
			t.Fatal("accepted unignored .secrets path inside git repo")
		}
	})

	t.Run("outside, traversal, and nested paths rejected", func(t *testing.T) {
		repo := initTempGitRepo(t, "/.secrets/\n")
		for _, path := range []string{
			filepath.Join(repo, "cap.jsonl"),
			filepath.Join(repo, "other", "cap.jsonl"),
			filepath.Join(repo, ".secrets", "..", "cap.jsonl"),
			filepath.Join(repo, ".secrets", "nested", "cap.jsonl"),
			filepath.Join(repo, ".secrets"),
		} {
			if w, err := openCaptureFile(path, 1024); err == nil {
				_ = w.close()
				t.Fatalf("accepted invalid capture path %s", path)
			}
		}
	})

	t.Run("existing file is never overwritten", func(t *testing.T) {
		repo := initTempGitRepo(t, "/.secrets/\n")
		secrets := filepath.Join(repo, ".secrets")
		if err := os.Mkdir(secrets, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(secrets, "existing.jsonl")
		if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
		if w, err := openCaptureFile(path, 1024); err == nil {
			_ = w.close()
			t.Fatal("overwrote existing capture file")
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "original" {
			t.Fatalf("existing file changed: %q, %v", data, err)
		}
	})

	t.Run("symlink dir, symlink target, and non-private dir rejected", func(t *testing.T) {
		repo := initTempGitRepo(t, "/.secrets/\n")
		realDir := t.TempDir()
		symlinkSecrets := filepath.Join(repo, ".secrets")
		if err := os.Symlink(realDir, symlinkSecrets); err != nil {
			t.Fatal(err)
		}
		if w, err := openCaptureFile(filepath.Join(symlinkSecrets, "cap.jsonl"), 1024); err == nil {
			_ = w.close()
			t.Fatal("accepted symlink .secrets directory")
		}
		if err := os.Remove(symlinkSecrets); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(symlinkSecrets, 0o700); err != nil {
			t.Fatal(err)
		}
		// A restrictive umask would strip the permissions this test needs to reject.
		if err := os.Chmod(symlinkSecrets, 0o755); err != nil {
			t.Fatal(err)
		}
		if w, err := openCaptureFile(filepath.Join(symlinkSecrets, "cap.jsonl"), 1024); err == nil {
			_ = w.close()
			t.Fatal("accepted group/world-accessible .secrets directory")
		}
		if err := os.Chmod(symlinkSecrets, 0o700); err != nil {
			t.Fatal(err)
		}
		outsideTarget := filepath.Join(realDir, "outside.jsonl")
		linkTarget := filepath.Join(symlinkSecrets, "link.jsonl")
		if err := os.Symlink(outsideTarget, linkTarget); err != nil {
			t.Fatal(err)
		}
		if w, err := openCaptureFile(linkTarget, 1024); err == nil {
			_ = w.close()
			t.Fatal("accepted symlink target inside .secrets")
		}
	})

	t.Run("missing git fails closed", func(t *testing.T) {
		repo := initTempGitRepo(t, "/.secrets/\n")
		t.Setenv("PATH", t.TempDir())
		path := filepath.Join(repo, ".secrets", "cap.jsonl")
		if w, err := openCaptureFile(path, 1024); err == nil {
			_ = w.close()
			t.Fatal("accepted capture path when git is missing")
		}
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("capture file should not be created when git is missing (stat err=%v)", statErr)
		}
	})
}

func TestCaptureCancelDuringHandshakeDoesNotReportTimeout(t *testing.T) {
	p := startFakeProbePrinter(t, "X1C-SYNTH-006", "test-access-code")
	p.version = nil
	repo := initTempGitRepo(t, "/.secrets/\n")
	capturePath := filepath.Join(repo, ".secrets", "canceled.jsonl")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	err := runCapture(ctx, captureOptions{
		address:          p.address(),
		serial:           p.serial,
		codeFile:         p.codeFile,
		pin:              p.fingerprint,
		duration:         500 * time.Millisecond,
		captureFile:      capturePath,
		maxBytes:         defaultCaptureMaxBytes,
		handshakeTimeout: 5 * time.Second,
	}, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "timed out") {
		t.Fatalf("cancel reported misleading timeout: %v", err)
	}
	if _, statErr := os.Stat(capturePath); !os.IsNotExist(statErr) {
		t.Fatalf("capture file should not remain after handshake cancel (stat err=%v)", statErr)
	}
}

func TestProbeCLIFlagValidation(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "panda-connect-probe")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	for _, args := range [][]string{
		{"-inspect-certificate", "-capture-identity", "-capture-file", ".secrets/x.jsonl"},
		{"-capture-file", ".secrets/x.jsonl"},
		{"-capture-max-bytes", "1024"},
		{"-capture-identity"},
	} {
		cmd := exec.Command(bin, args...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected failure for args %v, got output %s", args, out)
		}
	}
}
