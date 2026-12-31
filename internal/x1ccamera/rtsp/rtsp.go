// Package rtsp reads the H.264 live view of one X1 Carbon on the local network. It is a deliberately narrow RTSP/1.0
// client: one certificate-pinned TLS connection to port 322, one video track, RTP interleaved on that same connection
// and Digest authentication as bblp. It never listens, relays, follows redirects, reconnects or sends credentials
// before the certificate matched its pin. RTP depacketization is left to the caller.
//
// Limitations: a later authentication challenge (such as a stale nonce) ends the stream; RTCP is discarded and no
// receiver reports are sent, so the session is kept alive with OPTIONS; packets are passed on in arrival order without
// sequence checks; and any media sent before the PLAY reply is dropped.
package rtsp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/skaronator/panda-connect/internal/printertls"
	"github.com/skaronator/panda-connect/internal/secret"
)

// Failures returned by Stream. They are fixed and never carry network error text, addresses, credentials or anything
// the camera sent.
var (
	ErrConfig      = errors.New("x1c camera: invalid configuration")
	ErrPin         = errors.New("x1c camera: certificate does not match the approved pin")
	ErrAuth        = errors.New("x1c camera: authentication failed")
	ErrUnavailable = errors.New("x1c camera: unavailable")
	ErrProtocol    = errors.New("x1c camera: unsupported or invalid response")
)

// Track describes the H.264 video track of a stream.
type Track struct {
	PayloadType   uint8    // RTP payload type of every packet passed to onPacket
	ParameterSets [][]byte // raw SPS and PPS NAL units from the SDP; nil if it carries none
}

const (
	port    = 322
	path    = "/streaming/live/1"
	channel = 0 // interleaved RTP channel; RTCP uses the next one
)

// limits bounds how long a silent or slow camera is tolerated.
type limits struct {
	setup    time.Duration // from dialing to the PLAY reply
	idle     time.Duration // between RTP packets, and for one keepalive write
	teardown time.Duration // for TEARDOWN and its reply
}

// harness is the one loopback address Stream accepts, for the embedded synthetic printer of the integration tests.
var harness = netip.AddrFrom4([4]byte{127, 0, 0, 1})

var defaultLimits = limits{setup: 15 * time.Second, idle: 15 * time.Second, teardown: time.Second}

// Stream plays the live view of the X1 Carbon at host, an RFC 1918 IPv4 address, or exactly 127.0.0.1 for the
// network-less integration harness. pin is the SHA-256 fingerprint of its certificate, required for either, and
// accessCodeFile holds its LAN access code. The port is always 322.
//
// After the camera accepted PLAY, Stream calls start once and then onPacket for each complete RTP packet, all on the
// calling goroutine. A packet is only valid until onPacket returns. A callback that blocks stalls the stream, and
// cancellation cannot interrupt it.
//
// Stream always returns a non-nil error: the error of a callback unchanged, ctx.Err() after cancellation, or one of the
// errors of this package. It makes a single attempt; reconnecting is up to the caller.
func Stream(ctx context.Context, host, pin, accessCodeFile string,
	start func(Track) error, onPacket func([]byte) error) error {
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() || !ip.IsPrivate() && ip != harness {
		return ErrConfig
	}
	return stream(ctx, netip.AddrPortFrom(ip, port).String(), pin, accessCodeFile, defaultLimits, start, onPacket)
}

type session struct {
	ctx    context.Context
	limits limits
	conn   *tls.Conn
	reader *bufio.Reader
	url    string // request URL without credentials
	code   string
	auth   *challenge // set once, after the first reply
	id     string     // RTSP session, set by SETUP
	cseq   int
	frame  []byte // reused for interleaved payloads
}

func stream(ctx context.Context, address, pin, accessCodeFile string, lim limits,
	start func(Track) error, onPacket func([]byte) error) error {
	if start == nil || onPacket == nil {
		return ErrConfig
	}
	cfg, err := printertls.Config(map[string]string{"tls_fingerprint": pin})
	if err != nil {
		return ErrConfig
	}
	verifyPin := cfg.VerifyConnection
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if verifyPin(state) != nil {
			return ErrPin
		}
		return nil
	}
	code, err := secret.Read(accessCodeFile)
	if err != nil {
		return ErrConfig
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	deadline := time.Now().Add(lim.setup)
	socket, err := (&net.Dialer{Deadline: deadline}).DialContext(ctx, "tcp4", address)
	if err != nil {
		return ioError(ctx)
	}
	s := &session{ctx: ctx, limits: lim, conn: tls.Client(socket, cfg), url: "rtsps://" + address + path, code: code,
		frame: make([]byte, 1<<16)}
	defer s.conn.NetConn().Close() // without the close_notify of tls.Conn.Close, which may block
	s.reader = bufio.NewReaderSize(s.conn, maxLine)
	_ = socket.SetDeadline(deadline)

	// Cancellation expires the deadlines, which unblocks I/O but leaves the connection usable for TEARDOWN.
	expired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = socket.SetDeadline(time.Unix(1, 0))
		close(expired)
	})
	defer func() {
		if !stop() {
			<-expired // it must not expire the TEARDOWN deadline
		}
		s.teardown()
	}()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if err := s.conn.HandshakeContext(ctx); err != nil {
		if errors.Is(err, ErrPin) {
			return ErrPin
		}
		return ioError(ctx)
	}
	track, keepalive, err := s.play()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := start(track); err != nil {
		return err
	}
	return s.receive(track, keepalive, onPacket)
}

// ioError is the sanitized form of any network failure.
func ioError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrUnavailable
}

// play negotiates the stream and returns its track and the keepalive interval.
func (s *session) play() (Track, time.Duration, error) {
	none := Track{}
	reply, err := s.roundTrip("DESCRIBE", s.url, "Accept: application/sdp")
	if err != nil {
		return none, 0, err
	}
	// The camera is known to require Digest, so anything but one challenge is unexpected.
	if reply.status != 401 {
		if err := statusError(reply.status); err != nil {
			return none, 0, err
		}
		return none, 0, ErrProtocol
	}
	if s.auth = parseChallenge(reply.header["www-authenticate"]); s.auth == nil {
		return none, 0, ErrAuth
	}

	reply, err = s.request("DESCRIBE", s.url, "Accept: application/sdp")
	if err != nil {
		return none, 0, err
	}
	mediaType, _, _ := strings.Cut(reply.get("content-type"), ";")
	if !strings.EqualFold(mediaType, "application/sdp") {
		return none, 0, ErrProtocol
	}
	track, control, err := parseSDP(reply.body)
	if err != nil {
		return none, 0, err
	}
	setupURL, ok := s.controlURL(control)
	if !ok {
		return none, 0, ErrProtocol
	}

	reply, err = s.request("SETUP", setupURL, "Transport: RTP/AVP/TCP;unicast;interleaved=0-1")
	if err != nil {
		return none, 0, err
	}
	id, timeout, ok := parseSession(reply.get("session"))
	if !ok {
		return none, 0, ErrProtocol
	}
	s.id = id // the camera now holds a session, so TEARDOWN it even if the transport is refused
	if !interleaved(reply.get("transport")) {
		return none, 0, ErrProtocol
	}

	if _, err = s.request("PLAY", s.url); err != nil {
		return none, 0, err
	}
	return track, min(timeout/2, 30*time.Second), nil
}

// receive delivers RTP packets until something fails.
func (s *session) receive(track Track, keepalive time.Duration, onPacket func([]byte) error) error {
	answered := s.cseq // keepalives are the only requests from here on, and are answered in order
	media := time.Now()
	ping := media.Add(keepalive)
	for {
		if !time.Now().Before(ping) {
			_ = s.conn.SetWriteDeadline(time.Now().Add(s.limits.idle))
			if err := s.ctx.Err(); err != nil {
				return err
			}
			if err := s.send("OPTIONS", s.url); err != nil {
				return err
			}
			ping = time.Now().Add(keepalive)
		}
		// Check after setting the deadline so that a concurrent cancellation is never overwritten.
		_ = s.conn.SetReadDeadline(media.Add(s.limits.idle))
		if err := s.ctx.Err(); err != nil {
			return err
		}
		reply, from, packet, err := s.next()
		if err != nil {
			return err
		}
		switch {
		case reply != nil:
			if answered >= s.cseq || reply.cseq != answered+1 {
				return ErrProtocol
			}
			answered++
			if err := statusError(reply.status); err != nil {
				return err
			}
		case from == channel:
			if len(packet) < 12 || packet[0]>>6 != 2 {
				return ErrProtocol
			}
			if packet[1]&0x7f != track.PayloadType {
				continue
			}
			if err := onPacket(packet); err != nil {
				return err
			}
			media = time.Now()
		case from != channel+1:
			return ErrProtocol
		}
	}
}

// teardown ends an established session if the connection still works. Failures are of no consequence.
func (s *session) teardown() {
	if s.id == "" {
		return
	}
	_ = s.conn.NetConn().SetDeadline(time.Now().Add(s.limits.teardown))
	if s.send("TEARDOWN", s.url) != nil {
		return
	}
	// Drain up to the reply: closing with unread data resets the connection, which can discard the request.
	for {
		reply, _, _, err := s.next()
		if err != nil || reply != nil && reply.cseq == s.cseq {
			return
		}
	}
}

// send writes one request. headers and url must not contain anything unvalidated from the camera.
func (s *session) send(method, url string, headers ...string) error {
	s.cseq++
	var b strings.Builder
	b.WriteString(method + " " + url + " RTSP/1.0\r\n")
	b.WriteString("CSeq: " + strconv.Itoa(s.cseq) + "\r\nUser-Agent: panda-connect\r\n")
	if s.auth != nil {
		b.WriteString("Authorization: " + s.auth.authorize(method, url, s.code) + "\r\n")
	}
	if s.id != "" {
		b.WriteString("Session: " + s.id + "\r\n")
	}
	for _, header := range headers {
		b.WriteString(header + "\r\n")
	}
	b.WriteString("\r\n")
	if _, err := s.conn.Write([]byte(b.String())); err != nil {
		return ioError(s.ctx)
	}
	return nil
}

// roundTrip sends a request during setup and returns its reply, skipping any media that precedes it.
func (s *session) roundTrip(method, url string, headers ...string) (*response, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.send(method, url, headers...); err != nil {
		return nil, err
	}
	for {
		reply, _, _, err := s.next()
		if err != nil {
			return nil, err
		}
		if reply != nil {
			if reply.cseq != s.cseq {
				return nil, ErrProtocol
			}
			return reply, nil
		}
	}
}

// request is a roundTrip that must succeed.
func (s *session) request(method, url string, headers ...string) (*response, error) {
	reply, err := s.roundTrip(method, url, headers...)
	if err != nil {
		return nil, err
	}
	return reply, statusError(reply.status)
}

func statusError(status int) error {
	switch status {
	case 200:
		return nil
	case 401, 403:
		return ErrAuth
	case 404, 453, 503:
		return ErrUnavailable
	default: // includes redirects, which are never followed
		return ErrProtocol
	}
}
