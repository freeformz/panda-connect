package ftps

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const x1cTestCode = "test-code"

// x1cFake is a scripted implicit-FTPS server. Configure its fields before calling start.
type x1cFake struct {
	replies  map[string]string // verb -> reply sent instead of the default behavior
	files    map[string]string // "LIST /dir" or "RETR /file" -> data
	stored   map[string][]byte // staged path -> data received by STOR
	finals   map[string]string // transfer command -> reply replacing 226
	dataTLS  *tls.Config       // replaces the control TLS config on data connections
	stallAt  string            // "login", "data-tls", "data" or "completion"
	stalled  chan struct{}     // signalled when stallAt is reached
	release  chan struct{}     // closed at test cleanup
	accepted atomic.Int64
	storRead chan x1cStoreRead // when set, receives everything read from each STOR data connection

	address, pin string
	config       *tls.Config

	mu       sync.Mutex
	commands []string
	sockets  []io.Closer
	wg       sync.WaitGroup
}

// x1cStoreRead is what the fake read from a STOR data connection, including any bytes read before a failure.
type x1cStoreRead struct {
	body []byte
	err  error
}

func x1cCertificate(t *testing.T, notAfter time.Time) (*tls.Config, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	cfg := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}
	return cfg, hex.EncodeToString(sum[:])
}

func newX1CFake(t *testing.T) *x1cFake {
	t.Helper()
	cfg, pin := x1cCertificate(t, time.Now().Add(time.Hour))
	return &x1cFake{
		replies: map[string]string{},
		finals:  map[string]string{},
		files:   map[string]string{"LIST /": "drwxr-xr-x 1 u g 0 Nov 17 12:00 cache\r\n", "RETR /cache/a b.3mf": "archive bytes"},
		stored:  map[string][]byte{},
		stalled: make(chan struct{}, 1),
		release: make(chan struct{}),
		config:  cfg,
		pin:     pin,
	}
}

func (f *x1cFake) track(c io.Closer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sockets = append(f.sockets, c)
}

func (f *x1cFake) start(t *testing.T) *x1cFake {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.address = listener.Addr().String()
	f.track(listener)
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			f.accepted.Add(1)
			f.track(c)
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				defer func() { _ = c.Close() }()
				f.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		close(f.release)
		f.mu.Lock()
		for _, c := range f.sockets {
			_ = c.Close()
		}
		f.mu.Unlock()
		f.wg.Wait()
	})
	return f
}

// stall blocks the fake at the configured point until cleanup.
func (f *x1cFake) stall(at string) bool {
	if f.stallAt != at {
		return false
	}
	f.stalled <- struct{}{}
	<-f.release
	return true
}

func (f *x1cFake) serve(socket net.Conn) {
	c := tls.Server(socket, f.config)
	if c.Handshake() != nil {
		return
	}
	write := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	write("220-fake X1C\r\n multiline\r\n220 ready")
	reader := bufio.NewReader(c)
	var passive net.Listener
	var renameFrom string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		f.mu.Lock()
		f.commands = append(f.commands, line)
		f.mu.Unlock()
		if verb == "USER" && f.stall("login") {
			return
		}
		if reply, ok := f.replies[verb]; ok {
			write(reply)
			continue
		}
		switch verb {
		case "USER":
			write("331 password required")
		case "PASS":
			if arg != x1cTestCode {
				write("530 refused " + arg)
				continue
			}
			write("230 logged in")
		case "PBSZ", "PROT", "TYPE":
			write("200 OK")
		case "EPSV", "PASV":
			passive, err = net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return
			}
			f.track(passive)
			_, port, _ := net.SplitHostPort(passive.Addr().String())
			if verb == "EPSV" {
				write("229 Entering Extended Passive Mode (|||" + port + "|)")
			} else {
				// A foreign host that the client must ignore.
				n, _ := strconv.Atoi(port)
				write("227 Entering Passive Mode (203,0,113,9," + strconv.Itoa(n>>8) + "," + strconv.Itoa(n&255) + ")")
			}
		case "STOR":
			write("150 data follows")
			raw, err := passive.Accept()
			_ = passive.Close()
			if err != nil {
				return
			}
			f.track(raw)
			cfg := f.config
			if f.dataTLS != nil {
				cfg = f.dataTLS
			}
			data := tls.Server(raw, cfg)
			if data.Handshake() != nil {
				_ = raw.Close()
				continue
			}
			content, err := io.ReadAll(data)
			if f.storRead != nil {
				f.storRead <- x1cStoreRead{content, err}
			}
			if err != nil {
				_ = raw.Close()
				continue
			}
			f.mu.Lock()
			f.stored[arg] = content
			f.mu.Unlock()
			if f.stall("data") {
				return
			}
			_ = data.Close()
			if f.stall("completion") {
				return
			}
			if final, ok := f.finals[line]; ok {
				write(final)
			} else {
				write("226 done")
			}
		case "RNFR":
			f.mu.Lock()
			_, ok := f.stored[arg]
			f.mu.Unlock()
			if !ok {
				write("550 not found")
				continue
			}
			renameFrom = arg
			write("350 ready")
		case "RNTO":
			if renameFrom == "" {
				write("503 bad sequence")
				continue
			}
			f.mu.Lock()
			f.stored[arg] = f.stored[renameFrom]
			delete(f.stored, renameFrom)
			f.mu.Unlock()
			renameFrom = ""
			write("250 renamed")
		case "LIST", "RETR":
			content, ok := f.files[line]
			if !ok {
				_ = passive.Close()
				write("550 not found")
				continue
			}
			write("150 data follows")
			raw, err := passive.Accept()
			_ = passive.Close()
			if err != nil {
				return
			}
			f.track(raw)
			// Wait for the ClientHello so the client is known to be inside its data handshake.
			if f.stallAt == "data-tls" {
				if _, err := io.ReadFull(raw, make([]byte, 1)); err != nil {
					return
				}
				f.stall("data-tls")
				return
			}
			cfg := f.config
			if f.dataTLS != nil {
				cfg = f.dataTLS
			}
			data := tls.Server(raw, cfg)
			if data.Handshake() != nil {
				_ = raw.Close()
				continue
			}
			_, _ = io.WriteString(data, content)
			if f.stall("data") {
				return
			}
			_ = data.Close()
			if f.stall("completion") {
				return
			}
			if final, ok := f.finals[line]; ok {
				write(final)
			} else {
				write("226 done")
			}
		default:
			write("502 unexpected")
		}
	}
}

func (f *x1cFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.commands)
}

func (f *x1cFake) open(t *testing.T, ctx context.Context) *X1C {
	t.Helper()
	x, err := OpenX1C(ctx, f.address, f.pin, x1cTestCode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.Close() })
	return x
}

func x1cContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func requireX1CError(t *testing.T, err error, stage X1CStage, reply int, cause error) {
	t.Helper()
	var failure *X1CError
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v, want *X1CError", err)
	}
	if failure.Stage != stage || failure.Reply != reply || failure.Err != cause {
		t.Fatalf("error = %q, want stage %q reply %d cause %v", err, stage, reply, cause)
	}
}

func TestX1CListAndRetrieve(t *testing.T) {
	f := newX1CFake(t).start(t)
	// The pin accepts the colon-separated form of the endpoint option.
	pairs := make([]string, 0, sha256.Size)
	for i := 0; i < len(f.pin); i += 2 {
		pairs = append(pairs, strings.ToUpper(f.pin[i:i+2]))
	}
	x, err := OpenX1C(x1cContext(t), f.address, strings.Join(pairs, ":"), x1cTestCode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	listing, err := x.List("/", 1024)
	if err != nil || string(listing) != f.files["LIST /"] {
		t.Fatalf("list = %q, %v", listing, err)
	}
	// A limit equal to the size succeeds.
	body, err := x.Retrieve("/cache/a b.3mf", int64(len("archive bytes")))
	if err != nil || string(body) != "archive bytes" {
		t.Fatalf("retrieve = %q, %v", body, err)
	}
	want := X1CDiagnostics{TLSVersion: tls.VersionTLS12, PassiveCommand: "EPSV", DataResumed: true}
	if got := x.Diagnostics(); got != want {
		t.Fatalf("diagnostics = %+v", got)
	}
	commands := []string{"USER bblp", "PASS " + x1cTestCode, "PBSZ 0", "PROT P", "TYPE I", "EPSV", "LIST /", "EPSV", "RETR /cache/a b.3mf"}
	if got := f.sent(); !slices.Equal(got, commands) {
		t.Fatalf("commands = %q", got)
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = x.List("/", 1024)
	requireX1CError(t, err, X1CStageRequest, 0, ErrX1CClosed)
}

func TestX1CPassiveFallbackIgnoresReplyHost(t *testing.T) {
	f := newX1CFake(t)
	f.replies["EPSV"] = "500 unknown command"
	f.start(t)
	x := f.open(t, x1cContext(t))
	if body, err := x.Retrieve("/cache/a b.3mf", 1024); err != nil || string(body) != "archive bytes" {
		t.Fatalf("retrieve = %q, %v", body, err)
	}
	if got := x.Diagnostics().PassiveCommand; got != "PASV" {
		t.Fatalf("passive command = %q", got)
	}
}

func TestX1CPinMismatchSendsNoCredentials(t *testing.T) {
	f := newX1CFake(t).start(t)
	_, err := OpenX1C(x1cContext(t), f.address, strings.Repeat("0", 64), x1cTestCode)
	requireX1CError(t, err, X1CStageTLS, 0, ErrX1CPinMismatch)
	if got := f.sent(); len(got) != 0 {
		t.Fatalf("commands after pin mismatch: %q", got)
	}
}

func TestX1CExpiredPinnedLeafSendsNoCredentials(t *testing.T) {
	f := newX1CFake(t)
	f.config, f.pin = x1cCertificate(t, time.Now().Add(-time.Minute))
	f.start(t)
	_, err := OpenX1C(x1cContext(t), f.address, f.pin, x1cTestCode)
	requireX1CError(t, err, X1CStageTLS, 0, ErrX1CCertificateExpired)
	// An unapproved certificate is a mismatch whether or not it has expired.
	_, err = OpenX1C(x1cContext(t), f.address, strings.Repeat("0", 64), x1cTestCode)
	requireX1CError(t, err, X1CStageTLS, 0, ErrX1CPinMismatch)
	if got := f.sent(); len(got) != 0 {
		t.Fatalf("commands after certificate rejection: %q", got)
	}
}

func TestX1COpenRejectsInvalidArguments(t *testing.T) {
	f := newX1CFake(t).start(t)
	for name, args := range map[string][3]string{
		"no port":        {"127.0.0.1", f.pin, x1cTestCode},
		"no host":        {":990", f.pin, x1cTestCode},
		"named port":     {"127.0.0.1:ftps", f.pin, x1cTestCode},
		"zero port":      {"127.0.0.1:0", f.pin, x1cTestCode},
		"empty pin":      {f.address, "", x1cTestCode},
		"short pin":      {f.address, "abcd", x1cTestCode},
		"empty code":     {f.address, f.pin, ""},
		"command inject": {f.address, f.pin, "code\r\nDELE /x"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := OpenX1C(x1cContext(t), args[0], args[1], args[2])
			requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
		})
	}
	if got := f.accepted.Load(); got != 0 {
		t.Fatalf("invalid arguments dialed %d times", got)
	}
}

func TestX1COpenFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		verb, reply string
		stage       X1CStage
		code        int
	}{
		"user":      {"USER", "530 no", X1CStageLogin, 530},
		"password":  {"PASS", "530 no", X1CStageLogin, 530},
		"pbsz":      {"PBSZ", "500 no", X1CStageProtection, 500},
		"clear":     {"PROT", "536 no", X1CStageProtection, 536},
		"type":      {"TYPE", "504 no", X1CStageProtection, 504},
		"malformed": {"USER", "what", X1CStageLogin, 0},
		"long line": {"USER", "331 " + strings.Repeat("x", 8192), X1CStageLogin, 0},
		"endless":   {"USER", "331-" + strings.Repeat("\r\nmore", 200), X1CStageLogin, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newX1CFake(t)
			f.replies[tc.verb] = tc.reply
			f.start(t)
			x, err := OpenX1C(x1cContext(t), f.address, f.pin, x1cTestCode)
			if x != nil {
				t.Fatal("session returned with error")
			}
			requireX1CError(t, err, tc.stage, tc.code, nil)
			if strings.Contains(err.Error(), x1cTestCode) || strings.Contains(err.Error(), "127.0.0.1") {
				t.Fatalf("unsanitized error: %v", err)
			}
		})
	}
}

func TestX1CRejectsUnsafeRequestsLocally(t *testing.T) {
	f := newX1CFake(t).start(t)
	x := f.open(t, x1cContext(t))
	before := len(f.sent())
	for _, path := range []string{
		"", "cache", "//", "/cache/", "/../etc", "/cache/../x", "/a\r\nDELE /b", "/a\x00", "/*.3mf", "/a?", "/a%2fb", "/a\\b",
		"/a{b", "/a}b", "/a[1", "/a]1", "/cache/plate[1].3mf", "/{a,b}/x",
		"/" + strings.Repeat("a/", 600) + "a",
	} {
		_, err := x.List(path, 1024)
		requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
		_, err = x.Retrieve(path, 1024)
		requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	}
	_, err := x.Retrieve("/", 1024)
	requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	for _, limit := range []int64{0, -1, math.MaxInt64} {
		_, err := x.List("/", limit)
		requireX1CError(t, err, X1CStageRequest, 0, ErrX1CRequest)
	}
	if got := len(f.sent()); got != before {
		t.Fatalf("unsafe requests sent %d commands", got-before)
	}
	if _, err := x.List("/", 1024); err != nil {
		t.Fatalf("session unusable after local rejection: %v", err)
	}
}

func TestX1CRejectedPathKeepsSession(t *testing.T) {
	f := newX1CFake(t).start(t)
	x := f.open(t, x1cContext(t))
	_, err := x.List("/missing", 1024)
	requireX1CError(t, err, X1CStageCommand, 550, nil)
	_, err = x.Retrieve("/missing.3mf", 1024)
	requireX1CError(t, err, X1CStageCommand, 550, nil)
	if _, err := x.List("/", 1024); err != nil {
		t.Fatal(err)
	}
}

func TestX1CUnopenedDirectoryIsNotEmpty(t *testing.T) {
	f := newX1CFake(t)
	f.files["LIST /empty"], f.files["LIST /gone"] = "", ""
	f.finals["LIST /empty"] = "226 Directory send OK."
	f.finals["LIST /gone"] = "226 Transfer done (but failed to open directory)."
	f.start(t)
	x := f.open(t, x1cContext(t))
	listing, err := x.List("/gone", 1024)
	if listing != nil {
		t.Fatalf("data returned with failure: %q", listing)
	}
	requireX1CError(t, err, X1CStageCompletion, 226, ErrX1CDirectory)
	// The reply is final, so the same session still lists a genuinely empty directory.
	if listing, err := x.List("/empty", 1024); err != nil || len(listing) != 0 {
		t.Fatalf("empty list = %q, %v", listing, err)
	}
}

func TestX1CTransferFailuresCloseSession(t *testing.T) {
	otherCertificate, _ := x1cCertificate(t, time.Now().Add(time.Hour))
	for name, tc := range map[string]struct {
		configure func(*x1cFake)
		limit     int64
		stage     X1CStage
		reply     int
		cause     error
	}{
		"over limit":       {func(*x1cFake) {}, int64(len("archive bytes")) - 1, X1CStageTransfer, 0, ErrX1CLimit},
		"aborted transfer": {func(f *x1cFake) { f.finals["RETR /cache/a b.3mf"] = "426 aborted" }, 1024, X1CStageCompletion, 426, nil},
		"not resumed": {func(f *x1cFake) {
			// Same certificate, but the data connection cannot accept the control session ticket.
			f.dataTLS = &tls.Config{Certificates: f.config.Certificates, MaxVersion: tls.VersionTLS12, SessionTicketsDisabled: true}
		}, 1024, X1CStageDataTLS, 0, ErrX1CNotResumed},
		"data certificate": {func(f *x1cFake) { f.dataTLS = otherCertificate }, 1024, X1CStageDataTLS, 0, ErrX1CPinMismatch},
		"passive refused":  {func(f *x1cFake) { f.replies["EPSV"] = "421 busy" }, 1024, X1CStagePassive, 421, nil},
		"passive port":     {func(f *x1cFake) { f.replies["EPSV"] = "229 (|||70000|)" }, 1024, X1CStagePassive, 229, nil},
		"passive format": {func(f *x1cFake) {
			f.replies["EPSV"], f.replies["PASV"] = "502 no", "227 (1,2,3)"
		}, 1024, X1CStagePassive, 227, nil},
		"unexpected success": {func(f *x1cFake) { f.replies["RETR"] = "226 nothing" }, 1024, X1CStageCommand, 226, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newX1CFake(t)
			tc.configure(f)
			f.start(t)
			x := f.open(t, x1cContext(t))
			body, err := x.Retrieve("/cache/a b.3mf", tc.limit)
			if body != nil {
				t.Fatalf("data returned with failure: %q", body)
			}
			requireX1CError(t, err, tc.stage, tc.reply, tc.cause)
			_, err = x.List("/", 1024)
			requireX1CError(t, err, X1CStageRequest, 0, ErrX1CClosed)
		})
	}
}

func TestX1CCancellationDuringOpen(t *testing.T) {
	f := newX1CFake(t)
	f.stallAt = "login"
	f.start(t)
	ctx, cancel := context.WithCancel(x1cContext(t))
	defer cancel()
	go func() {
		select {
		case <-f.stalled:
		case <-ctx.Done():
		}
		cancel()
	}()
	_, err := OpenX1C(ctx, f.address, f.pin, x1cTestCode)
	requireX1CError(t, err, X1CStageLogin, 0, context.Canceled)
}

func TestX1CInterruptTransfer(t *testing.T) {
	for _, point := range []struct {
		at    string
		stage X1CStage
	}{{"data-tls", X1CStageDataTLS}, {"data", X1CStageTransfer}, {"completion", X1CStageCompletion}} {
		for _, how := range []string{"cancel", "deadline", "close"} {
			t.Run(point.at+" "+how, func(t *testing.T) {
				f := newX1CFake(t)
				f.stallAt = point.at
				f.start(t)
				ctx, cancel := context.WithCancel(x1cContext(t))
				want := context.Canceled
				if how == "deadline" {
					ctx, cancel = context.WithTimeout(t.Context(), time.Second)
					want = context.DeadlineExceeded
				}
				defer cancel()
				x := f.open(t, ctx)
				if how == "close" {
					want = ErrX1CClosed
				}
				result := make(chan error, 1)
				go func() {
					_, err := x.Retrieve("/cache/a b.3mf", 1024)
					result <- err
				}()
				select {
				case <-f.stalled:
				case <-time.After(5 * time.Second):
					t.Fatal("transfer never reached the stall point")
				}
				// The server can finish its side of the data handshake before the client does.
				for point.at == "data" && !x.Diagnostics().DataResumed && ctx.Err() == nil {
					time.Sleep(time.Millisecond)
				}
				switch how {
				case "cancel":
					cancel()
				case "close":
					_ = x.Close()
				}
				select {
				case err := <-result:
					// The client may still be reading data when the server has already finished writing it.
					var failure *X1CError
					if !errors.As(err, &failure) || failure.Err != want {
						t.Fatalf("error = %v, want cause %v", err, want)
					}
					if point.at != "completion" && failure.Stage != point.stage {
						t.Fatalf("stage = %q, want %q", failure.Stage, point.stage)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("transfer was not interrupted")
				}
			})
		}
	}
}

func TestX1CConcurrentOperationsAreSerialized(t *testing.T) {
	f := newX1CFake(t).start(t)
	x := f.open(t, x1cContext(t))
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if body, err := x.Retrieve("/cache/a b.3mf", 1024); err != nil || string(body) != "archive bytes" {
				t.Errorf("retrieve = %q, %v", body, err)
			}
			_ = x.Diagnostics()
		}()
	}
	wg.Wait()
}
