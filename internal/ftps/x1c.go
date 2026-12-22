package ftps

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/skaronator/panda-connect/internal/printertls"
)

// X1CStage names the protocol step at which an X1C FTPS operation failed.
type X1CStage string

// X1C FTPS protocol stages, in the order a session passes through them.
const (
	X1CStageRequest     X1CStage = "request"         // rejected locally; nothing was sent
	X1CStageConnect     X1CStage = "connect"         // control TCP connection
	X1CStageTLS         X1CStage = "control-tls"     // control TLS handshake and leaf pin
	X1CStageGreeting    X1CStage = "greeting"        // server greeting
	X1CStageLogin       X1CStage = "login"           // USER and PASS
	X1CStageProtection  X1CStage = "data-protection" // PBSZ, PROT P and TYPE I
	X1CStagePassive     X1CStage = "passive"         // EPSV or PASV
	X1CStageDataConnect X1CStage = "data-connect"    // data TCP connection to the control peer
	X1CStageCommand     X1CStage = "command"         // LIST or RETR
	X1CStageDataTLS     X1CStage = "data-tls"        // data TLS handshake, leaf pin and resumption
	X1CStageTransfer    X1CStage = "transfer"        // bounded data read
	X1CStageCompletion  X1CStage = "completion"      // final transfer reply
)

// Causes reported through X1CError. Context cancellation and deadline errors are reported the same way.
var (
	ErrX1CRequest     = errors.New("invalid request")
	ErrX1CPinMismatch = errors.New("certificate does not match the approved pin")
	// An expired leaf is refused even when pinned: Go never resumes its TLS session, so no transfer could succeed.
	ErrX1CCertificateExpired = errors.New("pinned certificate has expired")
	ErrX1CNotResumed         = errors.New("data connection did not resume the control TLS session")
	ErrX1CLimit              = errors.New("response exceeds the byte limit")
	ErrX1CDirectory          = errors.New("printer could not open the directory")
	ErrX1CClosed             = errors.New("session is closed")
)

// X1CError is a sanitized protocol failure. It never carries server text, addresses, paths or credentials, so a probe
// may record it.
type X1CError struct {
	Stage X1CStage
	Reply int   // FTP reply code that caused the failure, or zero when there was none
	Err   error // one of the ErrX1C causes or a context error, or nil
}

func (e *X1CError) Error() string {
	text := "x1c ftps: " + string(e.Stage) + " failed"
	if e.Reply != 0 {
		text += " (reply " + strconv.Itoa(e.Reply) + ")"
	}
	if e.Err != nil {
		text += ": " + e.Err.Error()
	}
	return text
}

// Unwrap exposes the cause to errors.Is.
func (e *X1CError) Unwrap() error { return e.Err }

// X1CDiagnostics records the protocol properties negotiated by a session.
type X1CDiagnostics struct {
	TLSVersion     uint16 // control connection TLS version
	PassiveCommand string // "EPSV" or "PASV" once a passive port was negotiated
	DataResumed    bool   // a protected data connection resumed the control TLS session
}

// X1C is a read-only implicit-FTPS session with one X1 Carbon. It can only list and retrieve. Data connections are
// TLS-protected, passive, dialed to the control peer and must resume the control TLS session. A failure closes the
// session, except a rejected LIST or RETR (reply 400 or above) and a directory the printer could not open.
type X1C struct {
	ctx     context.Context
	cfg     *tls.Config
	control *tls.Conn
	replies *bufio.Reader
	stop    func() bool

	operation sync.Mutex // serializes List and Retrieve on the control connection

	mu          sync.Mutex // guards the fields below; never held during network I/O
	socket      net.Conn   // TCP connection under control
	data        net.Conn   // TCP connection of the pending transfer
	closed      bool
	diagnostics X1CDiagnostics
}

// OpenX1C connects to addr (host:port), verifies that the leaf certificate matches pin (the SHA-256 tls_fingerprint of
// the X1C endpoint options) and has not expired before sending accessCode, and requests protected data connections. ctx bounds the whole
// session: canceling it closes every connection. Without a ctx deadline, a silent printer blocks until cancellation.
func OpenX1C(ctx context.Context, addr, pin, accessCode string) (*X1C, error) {
	invalid := &X1CError{Stage: X1CStageRequest, Err: ErrX1CRequest}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return nil, invalid
	}
	if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
		return nil, invalid
	}
	if accessCode == "" || strings.ContainsFunc(accessCode, unicode.IsControl) {
		return nil, invalid
	}
	cfg, err := printertls.Config(map[string]string{"tls_fingerprint": pin})
	if err != nil {
		return nil, invalid
	}
	// ServerName is the session cache key, so data connections on other ports resume the control session.
	cfg.ServerName = host
	cfg.ClientSessionCache = tls.NewLRUClientSessionCache(1)
	verifyPin := cfg.VerifyConnection
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if verifyPin(state) != nil {
			return ErrX1CPinMismatch
		}
		// The same test crypto/tls applies before offering a cached session.
		if time.Now().After(state.PeerCertificates[0].NotAfter) {
			return ErrX1CCertificateExpired
		}
		return nil
	}

	x := &X1C{ctx: ctx, cfg: cfg}
	socket, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, x.fail(X1CStageConnect, 0, nil)
	}
	x.socket = socket
	x.control = tls.Client(socket, cfg)
	x.replies = bufio.NewReaderSize(x.control, 4096)
	x.stop = context.AfterFunc(ctx, x.abort)
	if err := x.login(accessCode); err != nil {
		_ = x.Close()
		return nil, err
	}
	return x, nil
}

func (x *X1C) login(accessCode string) error {
	if err := x.control.HandshakeContext(x.ctx); err != nil {
		return x.fail(X1CStageTLS, 0, x1cCertificateCause(err))
	}
	x.mu.Lock()
	x.diagnostics.TLSVersion = x.control.ConnectionState().Version
	x.mu.Unlock()
	if code, _ := x.response(); code != 220 {
		return x.fail(X1CStageGreeting, code, nil)
	}
	for _, step := range []struct {
		stage   X1CStage
		command string
		want    int
	}{
		{X1CStageLogin, "USER bblp", 331},
		{X1CStageLogin, "PASS " + accessCode, 230},
		{X1CStageProtection, "PBSZ 0", 200},
		{X1CStageProtection, "PROT P", 200},
		{X1CStageProtection, "TYPE I", 200},
	} {
		if code, _ := x.command(step.command); code != step.want {
			return x.fail(step.stage, code, nil)
		}
	}
	return nil
}

// x1cCertificateCause returns the certificate rejection behind a handshake error, or nil. Other TLS errors are dropped
// because they are not sanitized.
func x1cCertificateCause(err error) error {
	for _, cause := range []error{ErrX1CPinMismatch, ErrX1CCertificateExpired} {
		if errors.Is(err, cause) {
			return cause
		}
	}
	return nil
}

// Diagnostics returns the negotiated protocol properties. It remains valid after failure or Close.
func (x *X1C) Diagnostics() X1CDiagnostics {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.diagnostics
}

// Close closes the session and interrupts a pending List or Retrieve.
func (x *X1C) Close() error {
	x.stop()
	x.abort()
	return nil
}

func (x *X1C) abort() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.closed = true
	// Close the TCP connections, not the TLS ones: a TLS close may block writing close_notify.
	_ = x.socket.Close()
	if x.data != nil {
		_ = x.data.Close()
	}
}

func (x *X1C) isClosed() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.closed
}

// fail builds the error for a stage. Cancellation and Close take precedence over the I/O failures they provoke.
func (x *X1C) fail(stage X1CStage, reply int, cause error) error {
	if err := x.ctx.Err(); err != nil {
		cause = err
	} else if x.isClosed() {
		cause = ErrX1CClosed
	}
	return &X1CError{Stage: stage, Reply: reply, Err: cause}
}

// response reads one bounded, possibly multiline FTP reply. The code is zero when the reply is unreadable or malformed.
func (x *X1C) response() (int, string) {
	var first string
	for i := 0; i < 128; i++ {
		line, err := x.replies.ReadSlice('\n')
		if err != nil {
			return 0, ""
		}
		text := strings.TrimRight(string(line), "\r\n")
		if i == 0 {
			if len(text) < 4 || (text[3] != ' ' && text[3] != '-') {
				return 0, ""
			}
			first = text[:3]
		}
		if len(text) < 4 || text[:3] != first || text[3] != ' ' {
			continue
		}
		code, err := strconv.Atoi(first)
		if err != nil || code < 100 || code > 599 {
			return 0, ""
		}
		return code, text[4:]
	}
	return 0, ""
}

// command sends one control command and returns its reply. Callers must reject control characters in arguments.
func (x *X1C) command(command string) (int, string) {
	if x.ctx.Err() != nil {
		return 0, ""
	}
	if _, err := io.WriteString(x.control, command+"\r\n"); err != nil {
		return 0, ""
	}
	return x.response()
}

// List returns the raw LIST response for an absolute directory path, at most limit bytes. A directory the printer
// reports it could not open fails with ErrX1CDirectory rather than listing as empty.
func (x *X1C) List(path string, limit int64) ([]byte, error) {
	if path != "/" && !x1cValidPath(path) {
		return nil, &X1CError{Stage: X1CStageRequest, Err: ErrX1CRequest}
	}
	return x.transfer("LIST", path, limit)
}

// Retrieve returns the content of the file at an absolute path, at most limit bytes. A printer or network that
// truncates the data connection may go unnoticed, so callers must compare the length with the listed size.
func (x *X1C) Retrieve(path string, limit int64) ([]byte, error) {
	if !x1cValidPath(path) {
		return nil, &X1CError{Stage: X1CStageRequest, Err: ErrX1CRequest}
	}
	return x.transfer("RETR", path, limit)
}

// x1cValidPath accepts only canonical absolute paths below the root, without characters vsftpd may expand.
func x1cValidPath(path string) bool {
	rest, absolute := strings.CutPrefix(path, "/")
	if !absolute || len(path) > 1024 || strings.ContainsAny(path, "{}[]") {
		return false
	}
	for _, segment := range strings.Split(rest, "/") {
		if !ValidSegment(segment) {
			return false
		}
	}
	return true
}

func (x *X1C) transfer(verb, path string, limit int64) ([]byte, error) {
	if limit <= 0 || limit == math.MaxInt64 {
		return nil, &X1CError{Stage: X1CStageRequest, Err: ErrX1CRequest}
	}
	x.operation.Lock()
	defer x.operation.Unlock()
	if x.ctx.Err() != nil || x.isClosed() {
		return nil, x.fail(X1CStageRequest, 0, ErrX1CClosed)
	}
	port, err := x.passive()
	if err != nil {
		x.abort()
		return nil, err
	}
	data, err := x.dialData(port)
	if err != nil {
		x.abort()
		return nil, err
	}
	defer func() {
		_ = data.Close()
		x.mu.Lock()
		x.data = nil
		x.mu.Unlock()
	}()
	// vsftpd expects the transfer request before the data TLS handshake.
	code, _ := x.command(verb + " " + path)
	if code != 150 && code != 125 {
		err = x.fail(X1CStageCommand, code, nil)
		// A rejection is a final reply, so the control connection stays usable.
		if code < 400 {
			x.abort()
		}
		return nil, err
	}
	body, err := x.receive(data, limit)
	if err != nil {
		x.abort()
		return nil, err
	}
	code, text := x.response()
	if code != 226 {
		err = x.fail(X1CStageCompletion, code, nil)
		x.abort()
		return nil, err
	}
	// Cancellation or Close during the final reply must not report success.
	if x.ctx.Err() != nil || x.isClosed() {
		return nil, x.fail(X1CStageCompletion, 0, ErrX1CClosed)
	}
	// vsftpd reports an unopenable directory as a successful, empty listing with this note.
	if verb == "LIST" && strings.Contains(strings.ToLower(text), "failed to open directory") {
		return nil, x.fail(X1CStageCompletion, 226, ErrX1CDirectory)
	}
	return body, nil
}

// passive negotiates a data port. Any host in the reply is ignored.
func (x *X1C) passive() (int, error) {
	verb := "EPSV"
	code, text := x.command(verb)
	// Fall back only when the server answered and refused EPSV.
	if code >= 500 {
		verb = "PASV"
		code, text = x.command(verb)
	}
	want := 229
	if verb == "PASV" {
		want = 227
	}
	if code != want {
		return 0, x.fail(X1CStagePassive, code, nil)
	}
	port := x1cPassivePort(verb, text)
	if port == 0 {
		return 0, x.fail(X1CStagePassive, code, nil)
	}
	x.mu.Lock()
	x.diagnostics.PassiveCommand = verb
	x.mu.Unlock()
	return port, nil
}

// x1cPassivePort parses the port of an EPSV "(|||port|)" or PASV "(h1,h2,h3,h4,p1,p2)" reply, returning zero if invalid.
func x1cPassivePort(verb, text string) int {
	_, inner, opened := strings.Cut(text, "(")
	inner, _, closed := strings.Cut(inner, ")")
	if !opened || !closed {
		return 0
	}
	if verb == "EPSV" {
		digits, prefixed := strings.CutPrefix(inner, "|||")
		digits, suffixed := strings.CutSuffix(digits, "|")
		port, err := strconv.ParseUint(digits, 10, 16)
		if !prefixed || !suffixed || err != nil {
			return 0
		}
		return int(port)
	}
	parts := strings.Split(inner, ",")
	if len(parts) != 6 {
		return 0
	}
	var numbers [6]int
	for i, part := range parts {
		number, err := strconv.ParseUint(part, 10, 8)
		if err != nil {
			return 0
		}
		numbers[i] = int(number)
	}
	return numbers[4]<<8 | numbers[5]
}

func (x *X1C) dialData(port int) (net.Conn, error) {
	peer, _, err := net.SplitHostPort(x.socket.RemoteAddr().String())
	if err != nil {
		return nil, x.fail(X1CStageDataConnect, 0, nil)
	}
	data, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(x.ctx, "tcp", net.JoinHostPort(peer, strconv.Itoa(port)))
	if err != nil {
		return nil, x.fail(X1CStageDataConnect, 0, nil)
	}
	x.mu.Lock()
	closed := x.closed
	if !closed {
		x.data = data
	}
	x.mu.Unlock()
	if closed {
		_ = data.Close()
		return nil, x.fail(X1CStageDataConnect, 0, nil)
	}
	return data, nil
}

// receive protects the data connection and reads it, discarding everything when it exceeds limit.
func (x *X1C) receive(data net.Conn, limit int64) ([]byte, error) {
	secure := tls.Client(data, x.cfg)
	if err := secure.HandshakeContext(x.ctx); err != nil {
		return nil, x.fail(X1CStageDataTLS, 0, x1cCertificateCause(err))
	}
	if !secure.ConnectionState().DidResume {
		return nil, x.fail(X1CStageDataTLS, 0, ErrX1CNotResumed)
	}
	x.mu.Lock()
	x.diagnostics.DataResumed = true
	x.mu.Unlock()
	body, err := io.ReadAll(io.LimitReader(secure, limit+1))
	if err != nil {
		return nil, x.fail(X1CStageTransfer, 0, nil)
	}
	if int64(len(body)) > limit {
		return nil, x.fail(X1CStageTransfer, 0, ErrX1CLimit)
	}
	// The final control reply decides success; a server that already closed may reject close_notify.
	_ = secure.Close()
	return body, nil
}
