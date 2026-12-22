package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/skaronator/panda-connect/internal/mqttwire"
	"github.com/skaronator/panda-connect/internal/printertls"
	"github.com/skaronator/panda-connect/internal/secret"
)

const (
	defaultCaptureMaxBytes  int64 = 4 << 20
	maxCaptureBytesLimit    int64 = 16 << 20
	maxCaptureDuration            = 10 * time.Minute
	captureHandshakeTimeout       = 15 * time.Second
	captureQueueSize              = 16
	captureSchemaVersion          = 1
)

var errCaptureSizeLimit = errors.New("capture size limit reached")

type captureOptions struct {
	address          string
	serial           string
	codeFile         string
	pin              string
	duration         time.Duration
	captureFile      string
	maxBytes         int64
	handshakeTimeout time.Duration
}

type captureIdentity struct {
	productName string
	firmware    string
}

type captureMetaRecord struct {
	Type           string `json:"type"`
	SchemaVersion  int    `json:"schema_version"`
	StartedAt      string `json:"started_at"`
	ProductName    string `json:"product_name"`
	Firmware       string `json:"firmware"`
	SerialVerified bool   `json:"serial_verified"`
	MaxBytes       int64  `json:"max_bytes"`
	Duration       string `json:"duration"`
}

type captureFrameRecord struct {
	Type       string          `json:"type"`
	Seq        int             `json:"seq"`
	ReceivedAt string          `json:"received_at"`
	Kind       string          `json:"kind"`
	Payload    json.RawMessage `json:"payload"`
}

type captureSummary struct {
	CaptureFile    string `json:"capture_file"`
	SerialVerified bool   `json:"serial_verified"`
	Frames         int    `json:"frames"`
	VersionFrames  int    `json:"version_frames"`
	StatusFrames   int    `json:"status_frames"`
	OtherFrames    int    `json:"other_frames"`
	Bytes          int64  `json:"bytes"`
	StopReason     string `json:"stop_reason"`
}

type capturedFrame struct {
	data []byte
	at   time.Time
}

type captureWriter struct {
	root     *os.Root
	file     *os.File
	base     string
	maxBytes int64
	written  int64
	keep     bool
	closed   bool
}

func (w *captureWriter) writeRecord(record any) error {
	encoded, err := json.Marshal(record)
	if err != nil {
		return errors.New("cannot encode capture record")
	}
	encoded = append(encoded, '\n')
	if w.written+int64(len(encoded)) > w.maxBytes {
		return errCaptureSizeLimit
	}
	n, err := w.file.Write(encoded)
	w.written += int64(n)
	if err != nil || n != len(encoded) {
		return errors.New("cannot write capture record")
	}
	return nil
}

func (w *captureWriter) close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	var firstErr error
	if w.keep {
		if err := w.file.Sync(); err != nil {
			firstErr = errors.New("cannot sync capture-file")
		}
	}
	if err := w.file.Close(); err != nil && firstErr == nil {
		firstErr = errors.New("cannot close capture-file")
	}
	if !w.keep {
		_ = w.root.Remove(w.base)
	}
	if err := w.root.Close(); err != nil && firstErr == nil {
		firstErr = errors.New("cannot close .secrets directory")
	}
	return firstErr
}

func openCaptureFile(rawPath string, maxBytes int64) (*captureWriter, error) {
	if rawPath == "" {
		return nil, errors.New("capture-file is required with -capture-identity")
	}
	for _, part := range strings.Split(filepath.ToSlash(rawPath), "/") {
		if part == ".." {
			return nil, errors.New("capture-file must not contain parent directory traversal")
		}
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return nil, errors.New("cannot resolve capture-file path")
	}
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)
	if filepath.Base(dir) != ".secrets" || base == "" || base == "." || base == ".." || base == ".secrets" {
		return nil, errors.New("capture-file must be a file directly inside a .secrets directory")
	}
	parent := filepath.Dir(dir)
	parentInfo, err := os.Stat(parent)
	if err != nil || !parentInfo.IsDir() {
		return nil, errors.New("parent directory of .secrets does not exist or is not a directory")
	}
	// Verify any existing .secrets path and Git ignore status before creating files or directories.
	info, statErr := os.Lstat(dir)
	if statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, errors.New(".secrets path must be a real directory, not a symlink")
		}
		if info.Mode().Perm()&0o077 != 0 {
			return nil, errors.New(".secrets directory must be private (no group or other permissions)")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, errors.New("cannot stat .secrets directory")
	}
	if err := ensureGitIgnoredIfInRepo(parent, filepath.Join(".secrets", base)); err != nil {
		return nil, err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, errors.New("cannot create private .secrets directory")
		}
	}
	info, err = os.Lstat(dir)
	if err != nil {
		return nil, errors.New("cannot stat .secrets directory")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New(".secrets path must be a real directory, not a symlink")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New(".secrets directory must be private (no group or other permissions)")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("cannot open .secrets directory")
	}
	rootInfo, err := root.Stat(".")
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode().Perm()&0o077 != 0 {
		_ = root.Close()
		return nil, errors.New(".secrets directory must be private (no group or other permissions)")
	}
	file, err := root.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = root.Close()
		if errors.Is(err, os.ErrExist) {
			return nil, errors.New("capture-file already exists; refusing to overwrite")
		}
		return nil, errors.New("cannot create private exclusive capture-file")
	}
	return &captureWriter{root: root, file: file, base: base, maxBytes: maxBytes}, nil
}

func ensureGitIgnoredIfInRepo(parent, relPath string) error {
	revParse := exec.Command("git", "-C", parent, "rev-parse", "--is-inside-work-tree")
	out, err := revParse.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 &&
			strings.Contains(strings.ToLower(string(exitErr.Stderr)), "not a git repository") {
			return nil
		}
		if errors.Is(err, exec.ErrNotFound) {
			return errors.New("git is required to verify capture-file is ignored")
		}
		return errors.New("cannot verify whether capture-file is ignored by git")
	}
	if strings.TrimSpace(string(out)) != "true" {
		return nil
	}
	check := exec.Command("git", "-C", parent, "check-ignore", "-q", "--", relPath)
	if err := check.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return errors.New("capture-file must be ignored by git")
		}
		return errors.New("cannot verify whether capture-file is ignored by git")
	}
	return nil
}

func runCapture(ctx context.Context, opts captureOptions, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.duration <= 0 || opts.duration > maxCaptureDuration {
		return fmt.Errorf("duration must be greater than 0 and at most %s", maxCaptureDuration)
	}
	if opts.maxBytes <= 0 || opts.maxBytes > maxCaptureBytesLimit {
		return fmt.Errorf("capture-max-bytes must be between 1 and %d", maxCaptureBytesLimit)
	}
	handshakeTimeout := opts.handshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = captureHandshakeTimeout
	}
	address, err := validateMQTTAddress(opts.address)
	if err != nil {
		return err
	}
	if err := validateSerial(opts.serial); err != nil {
		return err
	}
	code, err := secret.Read(opts.codeFile)
	if err != nil {
		return errors.New("cannot read a nonempty access_code_file (maximum 128 bytes)")
	}
	// Capture mode requires an exact SHA-256 certificate pin; ca_file and unverified TLS are not accepted.
	tlsConfig, err := printertls.Config(map[string]string{"tls_fingerprint": opts.pin})
	if err != nil {
		return err
	}
	writer, err := openCaptureFile(opts.captureFile, opts.maxBytes)
	if err != nil {
		return err
	}
	defer func() { _ = writer.close() }()

	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, handshakeTimeout)
	defer cancelHandshake()

	reports, err := openProbeReports(handshakeCtx, address, opts.serial, code, tlsConfig, handshakeTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	defer reports.client.Disconnect(0)
	identity, versionFrame, err := reports.identify(handshakeCtx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	meta := captureMetaRecord{
		Type:           "meta",
		SchemaVersion:  captureSchemaVersion,
		StartedAt:      versionFrame.at.UTC().Format(time.RFC3339Nano),
		ProductName:    identity.productName,
		Firmware:       identity.firmware,
		SerialVerified: true,
		MaxBytes:       opts.maxBytes,
		Duration:       opts.duration.String(),
	}
	if err := writer.writeRecord(meta); err != nil {
		if errors.Is(err, errCaptureSizeLimit) {
			return errors.New("capture-max-bytes is too small to record capture metadata")
		}
		return err
	}
	summary := captureSummary{
		CaptureFile:    opts.captureFile,
		SerialVerified: true,
	}
	if err := recordFrame(writer, &summary, versionFrame); err != nil {
		if errors.Is(err, errCaptureSizeLimit) {
			return errors.New("capture-max-bytes is too small to record get_version response")
		}
		return err
	}
	// Preserve the capture file from this point on; serial verification has succeeded and valid JSONL is on disk.
	writer.keep = true

	if err := reports.publish(handshakeCtx, "pushing", "pushall"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("cannot request initial printer state")
	}
	cancelHandshake()

	timer := time.NewTimer(opts.duration)
	defer timer.Stop()

captureLoop:
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			summary.StopReason = "duration"
			break captureLoop
		case <-reports.done:
			select {
			case err := <-reports.abortErr:
				return err
			default:
				return errors.New("printer session ended")
			}
		case frame := <-reports.incoming:
			if !json.Valid(frame.data) {
				return errors.New("printer sent malformed JSON frame")
			}
			if err := recordFrame(writer, &summary, frame); err != nil {
				if errors.Is(err, errCaptureSizeLimit) {
					summary.StopReason = "size_limit"
					break captureLoop
				}
				return err
			}
		}
	}

	reports.client.Disconnect(0)
	summary.Bytes = writer.written
	if err := writer.close(); err != nil {
		return err
	}
	if out != nil {
		if err := json.NewEncoder(out).Encode(summary); err != nil {
			return errors.New("cannot encode capture summary")
		}
	}
	return nil
}

// probeReports is one pinned MQTT connection that queues the unretained reports on the requested serial's topic.
type probeReports struct {
	client   mqtt.Client
	serial   string
	sequence atomic.Uint64
	incoming chan capturedFrame
	done     chan struct{}
	abortErr chan error
	stopOnce sync.Once
}

func (r *probeReports) stop() { r.stopOnce.Do(func() { close(r.done) }) }

func (r *probeReports) fail(err error) {
	select {
	case r.abortErr <- err:
	default:
	}
	r.stop()
}

// openProbeReports connects and subscribes without publishing anything. The caller disconnects r.client.
func openProbeReports(ctx context.Context, address, serial, code string, tlsConfig *tls.Config, timeout time.Duration) (*probeReports, error) {
	r := &probeReports{serial: serial, incoming: make(chan capturedFrame, captureQueueSize), done: make(chan struct{}), abortErr: make(chan error, 1)}
	reportTopic := "device/" + serial + "/report"

	var seed [4]byte
	_, _ = rand.Read(seed[:])
	r.sequence.Store(uint64(binary.BigEndian.Uint32(seed[:]) & 0x3fffffff))

	mqttOpts := mqtt.NewClientOptions().AddBroker("ssl://" + address).
		SetClientID("panda-connect-probe-" + rand.Text()[:12]).SetUsername("bblp").SetPassword(code).
		SetTLSConfig(tlsConfig).SetProtocolVersion(4).SetCleanSession(true).
		SetAutoReconnect(false).SetConnectRetry(false).SetConnectTimeout(timeout).
		SetWriteTimeout(timeout).SetKeepAlive(30 * time.Second).SetPingTimeout(10 * time.Second).
		SetOrderMatters(true)
	mqttOpts.SetCustomOpenConnectionFn(func(_ *url.URL, _ mqtt.ClientOptions) (net.Conn, error) {
		dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: timeout}, Config: tlsConfig}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			return nil, err
		}
		return &mqttwire.Conn{Conn: conn}, nil
	})
	mqttOpts.SetConnectionLostHandler(func(_ mqtt.Client, _ error) { r.stop() })
	mqttOpts.SetDefaultPublishHandler(func(_ mqtt.Client, msg mqtt.Message) {
		if msg.Topic() != reportTopic || msg.Retained() {
			return
		}
		if len(msg.Payload()) > mqttwire.MaxPayloadBytes {
			r.fail(errors.New("printer sent an oversized MQTT payload"))
			return
		}
		frame := append([]byte(nil), msg.Payload()...)
		select {
		case r.incoming <- capturedFrame{data: frame, at: time.Now().UTC()}:
		case <-r.done:
		default:
			r.fail(errors.New("capture queue overflowed before frames could be recorded"))
		}
	})

	r.client = mqtt.NewClient(mqttOpts)
	if err := awaitToken(ctx, r.client.Connect()); err != nil {
		r.client.Disconnect(0)
		return nil, fmt.Errorf("MQTT connection failed; check network, credentials and certificate: %w", err)
	}
	if err := awaitToken(ctx, r.client.Subscribe(reportTopic, 0, nil)); err != nil {
		r.client.Disconnect(0)
		return nil, errors.New("cannot subscribe to printer telemetry")
	}
	return r, nil
}

// identify sends get_version and waits for the single OTA module carrying the requested serial.
func (r *probeReports) identify(ctx context.Context) (captureIdentity, capturedFrame, error) {
	if err := r.publish(ctx, "info", "get_version"); err != nil {
		return captureIdentity{}, capturedFrame{}, errors.New("cannot request printer identity")
	}
	for {
		select {
		case frame := <-r.incoming:
			if !json.Valid(frame.data) {
				return captureIdentity{}, capturedFrame{}, errors.New("printer sent malformed JSON during identification")
			}
			id, found, err := validateCaptureIdentity(frame.data, r.serial)
			if err != nil {
				return captureIdentity{}, capturedFrame{}, err
			}
			if found {
				return id, frame, nil
			}
		case <-ctx.Done():
			return captureIdentity{}, capturedFrame{}, fmt.Errorf("printer identity timed out: %w", ctx.Err())
		case <-r.done:
			select {
			case err := <-r.abortErr:
				return captureIdentity{}, capturedFrame{}, err
			default:
				return captureIdentity{}, capturedFrame{}, errors.New("printer disconnected during identification")
			}
		}
	}
}

// publish sends one of the two read-only requests; everything else is refused.
func (r *probeReports) publish(ctx context.Context, section, command string) error {
	return publishReadOnlyCommand(ctx, r.client, r.serial, &r.sequence, section, command)
}

func recordFrame(writer *captureWriter, summary *captureSummary, frame capturedFrame) error {
	kind := classifyCaptureFrame(frame.data)
	rec := captureFrameRecord{
		Type:       "frame",
		Seq:        summary.Frames + 1,
		ReceivedAt: frame.at.UTC().Format(time.RFC3339Nano),
		Kind:       kind,
		Payload:    json.RawMessage(frame.data),
	}
	if err := writer.writeRecord(rec); err != nil {
		return err
	}
	summary.Frames++
	switch kind {
	case "get_version":
		summary.VersionFrames++
	case "status":
		summary.StatusFrames++
	default:
		summary.OtherFrames++
	}
	return nil
}

func validateMQTTAddress(address string) (string, error) {
	if strings.ContainsAny(address, "/@?#\r\n\t ") || address == "" {
		return "", errors.New("address must be a host or host:port, without credentials or a URL scheme")
	}
	if net.ParseIP(address) != nil {
		return net.JoinHostPort(address, "8883"), nil
	}
	if !strings.Contains(address, ":") {
		return net.JoinHostPort(address, "8883"), nil
	}
	host, port, err := net.SplitHostPort(address)
	n, numberErr := strconv.Atoi(port)
	if err != nil || numberErr != nil || host == "" || n < 1 || n > 65535 {
		return "", errors.New("address must contain a valid host and port")
	}
	return address, nil
}

func validateSerial(serial string) error {
	if serial == "" || len(serial) > 64 || strings.IndexFunc(serial, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-')
	}) >= 0 {
		return errors.New("serial must contain 1 to 64 letters, digits or hyphens")
	}
	return nil
}

func validateCaptureIdentity(frame []byte, serial string) (captureIdentity, bool, error) {
	var report struct {
		Info struct {
			Command string `json:"command"`
			Modules []struct {
				Name     string `json:"name"`
				Product  string `json:"product_name"`
				Serial   string `json:"sn"`
				Firmware string `json:"sw_ver"`
			} `json:"module"`
		} `json:"info"`
	}
	if err := json.Unmarshal(frame, &report); err != nil {
		return captureIdentity{}, true, errors.New("printer sent malformed JSON during identification")
	}
	if report.Info.Command != "get_version" {
		return captureIdentity{}, false, nil
	}
	var id captureIdentity
	found := false
	for _, module := range report.Info.Modules {
		if module.Name != "ota" {
			continue
		}
		if found {
			return captureIdentity{}, true, errors.New("printer reported multiple OTA identities")
		}
		found = true
		if module.Serial != serial {
			return captureIdentity{}, true, errors.New("reported printer serial does not match the endpoint")
		}
		id = captureIdentity{productName: module.Product, firmware: module.Firmware}
	}
	return id, found, nil
}

func classifyCaptureFrame(frame []byte) string {
	var envelope struct {
		Info struct {
			Command string `json:"command"`
		} `json:"info"`
		Print json.RawMessage `json:"print"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		return "other"
	}
	if envelope.Info.Command == "get_version" {
		return "get_version"
	}
	trimmed := bytes.TrimSpace(envelope.Print)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return "status"
	}
	return "other"
}

func publishReadOnlyCommand(ctx context.Context, client mqtt.Client, serial string, sequence *atomic.Uint64, section, command string) error {
	if !((section == "info" && command == "get_version") || (section == "pushing" && command == "pushall")) {
		return errors.New("refused command outside read-only capture allowlist")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	frame, err := json.Marshal(map[string]any{section: map[string]string{
		"command":     command,
		"sequence_id": fmt.Sprint(sequence.Add(1)),
	}})
	if err != nil {
		return err
	}
	return awaitToken(ctx, client.Publish("device/"+serial+"/request", 0, false, frame))
}

func awaitToken(ctx context.Context, token mqtt.Token) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-token.Done():
		return token.Error()
	}
}
