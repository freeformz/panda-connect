package ftps

import (
	"context"
	"crypto/tls"
	"io"
	"strings"

	"github.com/skaronator/panda-connect/internal/x1cupload"
)

const x1cStageCallbackPeriod = 64 << 10

// X1CWriter is an authenticated X1C FTPS session with narrowly scoped staging and publishing operations. It embeds
// X1C for the read-only List and Retrieve operations, while all writes remain constrained to the root staging and job
// paths accepted below.
type X1CWriter struct {
	*X1C

	staged      string
	stageFinish bool
}

// OpenX1CWriter connects to addr, authenticates with the pinned implicit-FTPS endpoint and prepares a session whose
// data connections must resume the control TLS session before any staged bytes are sent.
func OpenX1CWriter(ctx context.Context, addr, pin, accessCode string) (*X1CWriter, error) {
	x, err := OpenX1C(ctx, addr, pin, accessCode)
	if err != nil {
		return nil, err
	}
	return &X1CWriter{X1C: x}, nil
}

// Stage stores a bounded body at the exact root staging path. sent receives absolute byte counts at bounded intervals
// after the corresponding bytes have been successfully written to the protected data connection.
func (w *X1CWriter) Stage(path string, body []byte, sent func(int64)) error {
	if !x1cStagePath(path) || len(body) < 1 || len(body) > x1cupload.MaxBytes {
		return &X1CError{Stage: X1CStageRequest, Err: ErrX1CRequest}
	}
	w.operation.Lock()
	defer w.operation.Unlock()
	if w.ctx.Err() != nil || w.isClosed() {
		return w.fail(X1CStageRequest, 0, ErrX1CClosed)
	}
	if w.stageFinish {
		return &X1CError{Stage: X1CStageRequest, Err: ErrX1CRequest}
	}
	port, err := w.passive()
	if err != nil {
		w.abort()
		return err
	}
	data, err := w.dialData(port)
	if err != nil {
		w.abort()
		return err
	}
	defer func() {
		_ = data.Close()
		w.mu.Lock()
		w.data = nil
		w.mu.Unlock()
	}()
	// vsftpd expects the transfer request before the data TLS handshake.
	code, _ := w.command("STOR " + path)
	if code != 150 && code != 125 {
		err = w.fail(X1CStageCommand, code, nil)
		w.abort()
		return err
	}
	secure := tls.Client(data, w.cfg)
	if err := secure.HandshakeContext(w.ctx); err != nil {
		failure := w.fail(X1CStageDataTLS, 0, x1cCertificateCause(err))
		w.abort()
		return failure
	}
	if !secure.ConnectionState().DidResume {
		failure := w.fail(X1CStageDataTLS, 0, ErrX1CNotResumed)
		w.abort()
		return failure
	}
	w.mu.Lock()
	w.diagnostics.DataResumed = true
	w.mu.Unlock()
	if err := writeStageBody(secure, body, sent); err != nil {
		failure := w.fail(X1CStageTransfer, 0, nil)
		w.abort()
		return failure
	}
	if err := secure.Close(); err != nil {
		failure := w.fail(X1CStageTransfer, 0, nil)
		w.abort()
		return failure
	}
	code, _ = w.response()
	if code != 226 {
		failure := w.fail(X1CStageCompletion, code, nil)
		w.abort()
		return failure
	}
	if w.ctx.Err() != nil || w.isClosed() {
		return w.fail(X1CStageCompletion, 0, ErrX1CClosed)
	}
	w.staged = path
	w.stageFinish = true
	return nil
}

// Publish renames the most recently successfully staged root file to a safe root .gcode.3mf destination. It cannot
// exclude other writers on the printer, and no other remote paths are writable through this type.
func (w *X1CWriter) Publish(staged, destination string) error {
	if !x1cStagePath(staged) || !x1cPublishPath(destination) {
		return &X1CError{Stage: X1CStageRequest, Err: ErrX1CRequest}
	}
	w.operation.Lock()
	defer w.operation.Unlock()
	if w.ctx.Err() != nil || w.isClosed() {
		return w.fail(X1CStageRequest, 0, ErrX1CClosed)
	}
	if w.staged != staged {
		return &X1CError{Stage: X1CStageRequest, Err: ErrX1CRequest}
	}
	// Consume the one-use staging record before contacting the printer: no failed rename is retried.
	w.staged = ""
	code, _ := w.command("RNFR " + staged)
	if code != 350 {
		failure := w.fail(X1CStageCommand, code, nil)
		w.abort()
		return failure
	}
	if w.ctx.Err() != nil || w.isClosed() {
		failure := w.fail(X1CStageCommand, 0, ErrX1CClosed)
		w.abort()
		return failure
	}
	code, _ = w.command("RNTO " + destination)
	if code != 250 {
		failure := w.fail(X1CStageCommand, code, nil)
		w.abort()
		return failure
	}
	if w.ctx.Err() != nil || w.isClosed() {
		return w.fail(X1CStageCommand, 0, ErrX1CClosed)
	}
	return nil
}

func x1cStagePath(path string) bool {
	const prefix, suffix = "/panda-", ".part"
	if len(path) != len(prefix)+32+len(suffix) || !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return false
	}
	for _, c := range path[len(prefix) : len(path)-len(suffix)] {
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func x1cPublishPath(path string) bool {
	name, ok := strings.CutPrefix(path, "/")
	return ok && x1cupload.ValidName(name)
}

func writeStageBody(data io.Writer, body []byte, sent func(int64)) error {
	var total, reported int64
	for offset := 0; offset < len(body); {
		end := offset + x1cStageCallbackPeriod
		if end > len(body) {
			end = len(body)
		}
		for offset < end {
			n, err := data.Write(body[offset:end])
			if n > 0 {
				offset += n
				total += int64(n)
				if sent != nil && (total-reported >= x1cStageCallbackPeriod || total == int64(len(body))) {
					sent(total)
					reported = total
				}
			}
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrShortWrite
			}
		}
	}
	return nil
}
