package rtsp

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const testCode = "synthetic-code"

var (
	sps = []byte{0x67, 0x42, 0x00, 0x1f}
	pps = []byte{0x68, 0xce, 0x3c, 0x80}

	testSDP = "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=synthetic\r\nt=0 0\r\na=control:*\r\n" +
		"m=video 0 RTP/AVP 96\r\nc=IN IP4 0.0.0.0\r\na=rtpmap:96 H264/90000\r\n" +
		"a=fmtp:96 packetization-mode=1;sprop-parameter-sets=" +
		base64.StdEncoding.EncodeToString(sps) + "," + base64.StdEncoding.EncodeToString(pps) + "\r\n" +
		"a=control:track1\r\n"
)

type request struct {
	method, url string
	header      map[string]string
}

// camera is a scripted RTSPS server on loopback. Configure it before calling start.
type camera struct {
	sdp       string
	challenge string            // WWW-Authenticate value of the first reply
	replies   map[string]string // method -> whole reply to authenticated requests; %CSEQ% is substituted
	first     string            // reply to the first, unauthenticated, request
	transport string
	session   string
	frames    []byte        // written once after the PLAY reply
	repeat    []byte        // then written periodically until the connection fails
	silent    string        // method that gets no reply
	stalled   chan struct{} // signaled when silent is reached

	address, pin string
	config       *tls.Config

	mu       sync.Mutex
	requests []request
	received int // application bytes read
	accepted int
	sockets  []io.Closer
	wg       sync.WaitGroup
	done     chan struct{}
}

func certificate(t *testing.T) (*tls.Config, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	cfg := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion: tls.VersionTLS12}
	return cfg, hex.EncodeToString(sum[:])
}

func frame(channel byte, payload []byte) []byte {
	return append(binary.BigEndian.AppendUint16([]byte{'$', channel}, uint16(len(payload))), payload...)
}

func rtp(payloadType, marker byte) []byte {
	return []byte{0x80, payloadType, 0, marker, 0, 0, 0, 1, 0, 0, 0, 2, 0x65, marker}
}

func newCamera(t *testing.T) *camera {
	t.Helper()
	cfg, pin := certificate(t)
	return &camera{
		sdp:       testSDP,
		challenge: `Digest realm="synthetic realm", nonce="0123abcd"`,
		replies:   map[string]string{},
		transport: "RTP/AVP/TCP;unicast;interleaved=0-1",
		session:   "0A1B2C3D",
		repeat:    frame(0, rtp(96, 1)),
		stalled:   make(chan struct{}, 1),
		done:      make(chan struct{}),
		config:    cfg,
		pin:       pin,
	}
}

func (c *camera) start(t *testing.T) *camera {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.address = listener.Addr().String()
	c.sockets = append(c.sockets, listener)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		for {
			socket, err := listener.Accept()
			if err != nil {
				return
			}
			c.mu.Lock()
			c.accepted++
			c.sockets = append(c.sockets, socket)
			c.mu.Unlock()
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				defer socket.Close()
				c.serve(tls.Server(socket, c.config))
			}()
		}
	}()
	t.Cleanup(c.stop)
	return c
}

// stop closes the camera and waits for it, after which its records are complete.
func (c *camera) stop() {
	c.mu.Lock()
	select {
	case <-c.done:
	default:
		close(c.done)
		for _, socket := range c.sockets {
			_ = socket.Close()
		}
	}
	c.mu.Unlock()
	c.wg.Wait()
}

func (c *camera) serve(conn *tls.Conn) {
	var write sync.Mutex
	send := func(data string) error {
		write.Lock()
		defer write.Unlock()
		_, err := io.WriteString(conn, data)
		return err
	}
	var media sync.WaitGroup
	defer media.Wait()
	closed := make(chan struct{})
	defer close(closed)
	reader := bufio.NewReader(conn)
	for {
		var r request
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			c.mu.Lock()
			c.received += len(line)
			c.mu.Unlock()
			if line = strings.TrimRight(line, "\r\n"); line == "" {
				break
			}
			if r.method == "" {
				fields := strings.Fields(line)
				r = request{method: fields[0], url: fields[1], header: map[string]string{}}
				continue
			}
			name, value, _ := strings.Cut(line, ": ")
			r.header[name] = value
		}
		c.mu.Lock()
		c.requests = append(c.requests, r)
		c.mu.Unlock()
		if r.method == c.silent {
			c.stalled <- struct{}{}
			continue
		}
		cseq := r.header["CSeq"]
		ok := func(headers, body string) string {
			if body != "" {
				headers += "Content-Length: " + strconv.Itoa(len(body)) + "\r\n"
			}
			return "RTSP/1.0 200 OK\r\nCSeq: " + cseq + "\r\n" + headers + "\r\n" + body
		}
		reply, scripted := c.replies[r.method]
		switch {
		case r.header["Authorization"] == "":
			reply = c.first
			if reply == "" {
				reply = "RTSP/1.0 401 Unauthorized\r\nCSeq: %CSEQ%\r\nWWW-Authenticate: " + c.challenge + "\r\n\r\n"
			}
		case !validDigest(r):
			reply = "RTSP/1.0 401 Unauthorized\r\nCSeq: %CSEQ%\r\n\r\n"
		case scripted:
		case r.method == "DESCRIBE":
			reply = ok("Content-Type: application/sdp\r\nContent-Base: rtsps://192.0.2.1:1/elsewhere/\r\n", c.sdp)
		case r.method == "SETUP":
			reply = ok("Transport: "+c.transport+"\r\nSession: "+c.session+"\r\n", "")
		default:
			reply = ok("", "")
		}
		if send(strings.ReplaceAll(reply, "%CSEQ%", cseq)) != nil {
			return
		}
		if r.method == "PLAY" && strings.HasPrefix(reply, "RTSP/1.0 200") {
			media.Add(1)
			go func() {
				defer media.Done()
				if send(string(c.frames)) != nil || c.repeat == nil {
					return
				}
				for send(string(c.repeat)) == nil {
					select {
					case <-closed:
						return
					case <-c.done:
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
			}()
		}
	}
}

// validDigest checks an Authorization header independently of the client's construction.
func validDigest(r request) bool {
	p := map[string]string{}
	pairs := regexp.MustCompile(`(\w+)=(?:"([^"]*)"|([^, ]+))`)
	for _, m := range pairs.FindAllStringSubmatch(r.header["Authorization"], -1) {
		p[m[1]] = m[2] + m[3]
	}
	hash := func(s string) string { sum := md5.Sum([]byte(s)); return hex.EncodeToString(sum[:]) }
	middle := p["nonce"]
	if p["qop"] != "" {
		middle += ":" + p["nc"] + ":" + p["cnonce"] + ":" + p["qop"]
	}
	want := hash(hash("bblp:"+p["realm"]+":"+testCode) + ":" + middle + ":" + hash(r.method+":"+r.url))
	return p["username"] == "bblp" && p["uri"] == r.url && p["response"] == want
}

func (c *camera) seen() []request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests)
}

func (c *camera) methods() string {
	var methods []string
	for _, r := range c.seen() {
		methods = append(methods, r.method)
	}
	return strings.Join(methods, " ")
}

// waitFor blocks until the camera has recorded method.
func (c *camera) waitFor(t *testing.T, method string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(c.methods(), method); {
		if time.Now().After(deadline) {
			t.Fatalf("no %s among %q", method, c.methods())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func codeFile(t *testing.T, code string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "code")
	if err := os.WriteFile(path, []byte(code+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

var testLimits = limits{setup: 5 * time.Second, idle: 5 * time.Second, teardown: time.Second}

var errStop = errors.New("stop")

// play streams from c until the first packet, unless onPacket says otherwise.
func play(t *testing.T, c *camera, lim limits, onPacket func([]byte) error) error {
	t.Helper()
	if onPacket == nil {
		onPacket = func([]byte) error { return errStop }
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return stream(ctx, c.address, c.pin, codeFile(t, testCode), lim, func(Track) error { return nil }, onPacket)
}

func checkSanitized(t *testing.T, err error, c *camera) {
	t.Helper()
	for _, secret := range []string{testCode, c.address, "127.0.0.1", "rtsp", "synthetic"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q contains %q", err, secret)
		}
	}
}

func TestStream(t *testing.T) {
	for name, challenge := range map[string]string{
		"rfc2069": `Digest realm="synthetic realm", nonce="0123abcd"`,
		"qop":     `Digest realm="synthetic realm", nonce="0123abcd", qop="auth,auth-int", algorithm=MD5, opaque="o1"`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newCamera(t)
			c.challenge = challenge
			// Media before the start of the stream proper: RTCP and a foreign payload type are not delivered.
			c.frames = slices.Concat(frame(1, []byte{0x80, 200, 0, 0}), frame(0, rtp(97, 9)), frame(0, rtp(96, 0)))
			c.start(t)

			var events []string
			var track Track
			err := stream(context.Background(), c.address, strings.ToUpper(c.pin), codeFile(t, testCode), testLimits,
				func(got Track) error { track = got; events = append(events, "start"); return nil },
				func(packet []byte) error {
					events = append(events, hex.EncodeToString(packet))
					if len(events) == 3 {
						return errStop
					}
					return nil
				})
			if !errors.Is(err, errStop) {
				t.Fatalf("error = %v", err)
			}
			want := []string{"start", hex.EncodeToString(rtp(96, 0)), hex.EncodeToString(rtp(96, 1))}
			if !slices.Equal(events, want) {
				t.Errorf("events = %v", events)
			}
			if track.PayloadType != 96 || !slices.EqualFunc(track.ParameterSets, [][]byte{sps, pps}, slices.Equal) {
				t.Errorf("track = %+v", track)
			}

			c.waitFor(t, "TEARDOWN")
			if got := c.methods(); got != "DESCRIBE DESCRIBE SETUP PLAY TEARDOWN" {
				t.Fatalf("methods = %q", got)
			}
			base := "rtsps://" + c.address + "/streaming/live/1"
			for i, r := range c.seen() {
				url := base
				if r.method == "SETUP" {
					url += "/track1"
				}
				if r.url != url || r.header["CSeq"] != strconv.Itoa(i+1) {
					t.Errorf("request %d = %s %s CSeq %s", i, r.method, r.url, r.header["CSeq"])
				}
				if (r.header["Authorization"] == "") != (i == 0) {
					t.Errorf("request %d authorization = %q", i, r.header["Authorization"])
				}
				if (r.header["Session"] == "0A1B2C3D") != (i > 2) {
					t.Errorf("request %d session = %q", i, r.header["Session"])
				}
				for _, value := range r.header {
					if strings.Contains(value, testCode) {
						t.Errorf("request %d leaks the access code", i)
					}
				}
			}
		})
	}
}

func TestKeepalive(t *testing.T) {
	c := newCamera(t)
	c.session = "abc;timeout=1"
	c.start(t)
	until := time.Now().Add(1300 * time.Millisecond)
	err := play(t, c, testLimits, func([]byte) error {
		if time.Now().After(until) {
			return errStop
		}
		return nil
	})
	if !errors.Is(err, errStop) {
		t.Fatalf("error = %v", err)
	}
	c.waitFor(t, "TEARDOWN")
	if got := c.methods(); !strings.Contains(got, "PLAY OPTIONS OPTIONS") {
		t.Errorf("methods = %q", got)
	}
}

func TestPinMismatchSendsNothing(t *testing.T) {
	c := newCamera(t).start(t)
	_, other := certificate(t)
	c.pin = other
	err := play(t, c, testLimits, nil)
	if !errors.Is(err, ErrPin) {
		t.Fatalf("error = %v", err)
	}
	checkSanitized(t, err, c)
	c.stop()
	if c.received != 0 || c.accepted != 1 {
		t.Errorf("received %d bytes over %d connections", c.received, c.accepted)
	}
}

func TestFailures(t *testing.T) {
	reply := func(status string, headers ...string) string {
		return "RTSP/1.0 " + status + "\r\nCSeq: %CSEQ%\r\n" + strings.Join(append(headers, ""), "\r\n") + "\r\n"
	}
	first := func(text string) func(*camera) { return func(c *camera) { c.first = text } }
	challenge := func(text string) func(*camera) { return func(c *camera) { c.challenge = text } }
	on := func(method, text string) func(*camera) { return func(c *camera) { c.replies[method] = text } }
	transport := func(value string) func(*camera) { return func(c *camera) { c.transport = value } }
	sdp := func(old, new string) func(*camera) {
		return func(c *camera) { c.sdp = strings.Replace(testSDP, old, new, 1) }
	}
	control := func(value string) func(*camera) { return sdp("a=control:track1", "a=control:"+value) }
	sets := func(value string) func(*camera) {
		return sdp("sprop-parameter-sets=", "sprop-parameter-sets="+value+",")
	}

	const describe, authed = "DESCRIBE", "DESCRIBE DESCRIBE"
	const set, played = authed + " SETUP", authed + " SETUP PLAY"
	two := `Digest realm="r", nonce="n"` + "\r\nWWW-Authenticate: " + `Digest realm="r", nonce="m"`
	tests := []struct {
		name    string
		script  func(*camera)
		want    error
		methods string
	}{
		{"redirect", first(reply("302 Found", "Location: rtsps://192.0.2.1/x")), ErrProtocol, describe},
		{"redirect after auth", on("DESCRIBE", reply("301 Moved", "Location: rtsps://192.0.2.1/x")),
			ErrProtocol, authed},
		{"no challenge", first(reply("200 OK")), ErrProtocol, describe},
		{"busy", first(reply("453 Not Enough Bandwidth")), ErrUnavailable, describe},
		{"rejected credentials", on("DESCRIBE", reply("401 Unauthorized",
			`WWW-Authenticate: Digest realm="r", nonce="again"`)), ErrAuth, authed},
		{"forbidden play", on("PLAY", reply("403 Forbidden")), ErrAuth, played + " TEARDOWN"},
		{"basic only", challenge(`Basic realm="r"`), ErrAuth, describe},
		{"sha-256", challenge(`Digest realm="r", nonce="n", algorithm=SHA-256`), ErrAuth, describe},
		{"auth-int only", challenge(`Digest realm="r", nonce="n", qop="auth-int"`), ErrAuth, describe},
		{"no nonce", challenge(`Digest realm="r"`), ErrAuth, describe},
		{"escaped realm", challenge(`Digest realm="a\"b", nonce="n"`), ErrAuth, describe},
		{"two challenges", challenge(two), ErrAuth, describe},

		{"not rtsp", first("HTTP/1.1 200 OK\r\nCSeq: %CSEQ%\r\n\r\n"), ErrProtocol, describe},
		{"bare newline", first("RTSP/1.0 401 No\nCSeq: 1\n\n"), ErrProtocol, describe},
		{"control character", first(reply("401 No", "X: a\x00b")), ErrProtocol, describe},
		{"folded header", first(reply("401 No", "X: a", " b: c")), ErrProtocol, describe},
		{"long line", first(reply("401 No", "X: "+strings.Repeat("a", maxLine))), ErrProtocol, describe},
		{"many headers", first(reply("401 No", slices.Repeat([]string{"X: a"}, maxHeaders)...)), ErrProtocol, describe},
		{"wrong cseq", first("RTSP/1.0 200 OK\r\nCSeq: 9\r\n\r\n"), ErrProtocol, describe},
		{"duplicate cseq", first(reply("200 OK", "CSeq: 1")), ErrProtocol, describe},
		{"huge body", first(reply("401 No", "Content-Length: 999999999")), ErrProtocol, describe},
		{"duplicate length", first(reply("401 No", "Content-Length: 0", "Content-Length: 0")), ErrProtocol, describe},

		{"content type", on("DESCRIBE", reply("200 OK", "Content-Type: text/html")), ErrProtocol, authed},
		{"not sdp", sdp("v=0", "v=1"), ErrProtocol, authed},
		{"long sdp", sdp("t=0 0", strings.Repeat("a=x\r\n", maxSDPLines)), ErrProtocol, authed},
		{"audio only", sdp("m=video", "m=audio"), ErrProtocol, authed},
		{"two tracks", sdp("a=control:track1", "a=control:track1\r\nm=audio 0 RTP/AVP 97"), ErrProtocol, authed},
		{"static payload type", sdp("RTP/AVP 96", "RTP/AVP 26"), ErrProtocol, authed},
		{"not h264", sdp("H264/90000", "H265/90000"), ErrProtocol, authed},
		{"bad base64", sets("!!"), ErrProtocol, authed},
		{"not a parameter set", sets(base64.StdEncoding.EncodeToString([]byte{0x65, 1})), ErrProtocol, authed},
		{"control host", control("rtsps://192.0.2.1:322/streaming/live/1/track1"), ErrProtocol, authed},
		{"control userinfo", control("rtsp://u@127.0.0.1/streaming/live/1/track1"), ErrProtocol, authed},
		{"control scheme", control("http://127.0.0.1/streaming/live/1/track1"), ErrProtocol, authed},
		{"control path", control("../../other"), ErrProtocol, authed},
		{"control dots", control(".."), ErrProtocol, authed},
		{"control injection", control("a RTSP/1.0"), ErrProtocol, authed},
		{"control cr", control("a\rX: y"), ErrProtocol, authed},

		{"setup unavailable", on("SETUP", reply("503 Busy")), ErrUnavailable, set},
		{"no session", on("SETUP", reply("200 OK", "Transport: RTP/AVP/TCP;interleaved=0-1")), ErrProtocol, set},
		{"session injection", func(c *camera) { c.session = "a b" }, ErrProtocol, set},
		{"session timeout", func(c *camera) { c.session = "a;timeout=0" }, ErrProtocol, set},
		{"udp transport", transport("RTP/AVP;unicast;client_port=1-2"), ErrProtocol, set + " TEARDOWN"},
		{"other channels", transport("RTP/AVP/TCP;interleaved=2-3"), ErrProtocol, set + " TEARDOWN"},
		{"conflicting channels", transport("RTP/AVP/TCP;interleaved=0-1;interleaved=2-3"),
			ErrProtocol, set + " TEARDOWN"},

		{"unknown channel", func(c *camera) { c.frames = frame(7, rtp(96, 0)) }, ErrProtocol, played + " TEARDOWN"},
		{"short packet", func(c *camera) { c.frames = frame(0, []byte{0x80, 96}) }, ErrProtocol, played + " TEARDOWN"},
		{"unsolicited reply", func(c *camera) { c.frames = []byte("RTSP/1.0 200 OK\r\nCSeq: 4\r\n\r\n") },
			ErrProtocol, played + " TEARDOWN"},
		{"server request", func(c *camera) { c.frames = []byte("ANNOUNCE * RTSP/1.0\r\nCSeq: 1\r\n\r\n") },
			ErrProtocol, played + " TEARDOWN"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := newCamera(t)
			test.script(c)
			c.start(t)
			err := play(t, c, testLimits, nil)
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			checkSanitized(t, err, c)
			if strings.HasSuffix(test.methods, "TEARDOWN") {
				c.waitFor(t, "TEARDOWN")
			}
			c.stop()
			if got := c.methods(); got != test.methods || c.accepted != 1 {
				t.Errorf("methods = %q over %d connections, want %q", got, c.accepted, test.methods)
			}
			if last := c.seen()[len(c.seen())-1]; last.method == "TEARDOWN" && last.header["Session"] != "0A1B2C3D" {
				t.Errorf("TEARDOWN session = %q", last.header["Session"])
			}
		})
	}
}

func TestInterleaved(t *testing.T) {
	for transport, want := range map[string]bool{
		"RTP/AVP/TCP;unicast;interleaved=0-1":                 true,
		"RTP/AVP/TCP; unicast; interleaved = 0-1 ;ssrc=1A2B":  true,
		"RTP/AVP/TCP\t;\tinterleaved=0-1":                     true,
		"RTP/AVP/TCP;unicast":                                 false,
		"RTP/AVP;interleaved=0-1":                             false,
		"RTP/AVP/TCP;interleaved=0-1;interleaved=2-3":         false,
		"RTP/AVP/TCP;interleaved=2-3;interleaved=0-1":         false,
		"RTP/AVP/TCP;interleaved=0-1; Interleaved =2-3":       false,
		"RTP/AVP/TCP;interleaved=0-1;interleaved":             false,
		"RTP/AVP/TCP;interleaved=0-1;interleaved=0-1":         false,
		"RTP/AVP/TCP;interleaved=0-1,RTP/AVP;unicast":         false,
		"RTP/AVP/TCP;x=y,RTP/AVP/TCP;interleaved=2-3;unicast": false,
	} {
		if got := interleaved(transport); got != want {
			t.Errorf("interleaved(%q) = %v", transport, got)
		}
	}
}

func TestControlURL(t *testing.T) {
	s := &session{url: "rtsps://192.168.1.2:322/streaming/live/1"}
	for control, want := range map[string]string{
		"":       s.url,
		"*":      s.url,
		"track1": s.url + "/track1",
		"rtsp://192.168.1.2/streaming/live/1/trackID=0":   s.url + "/trackID=0",
		"rtsps://192.168.1.2:322/streaming/live/1/track1": s.url + "/track1",
	} {
		if got, ok := s.controlURL(control); !ok || got != want {
			t.Errorf("controlURL(%q) = %q, %v", control, got, ok)
		}
	}
	for _, control := range []string{
		"rtsps://192.168.1.2:554/streaming/live/1/track1",
		"rtsps://192.168.1.2:322/streaming/live/2/track1",
		"rtsps://192.168.1.2:322/streaming/live/1/a/b",
		"rtsps://192.168.1.2:322/streaming/live/1/%2e%2e",
		"rtsps://192.168.1.2:322/streaming/live/1/a?b",
	} {
		if got, ok := s.controlURL(control); ok {
			t.Errorf("controlURL(%q) = %q, want rejection", control, got)
		}
	}
}

func TestTimeouts(t *testing.T) {
	short := limits{setup: 300 * time.Millisecond, idle: 300 * time.Millisecond, teardown: 100 * time.Millisecond}
	for name, script := range map[string]func(*camera){
		"describe": func(c *camera) { c.silent = "DESCRIBE" },
		"play":     func(c *camera) { c.silent = "PLAY" },
		"no media": func(c *camera) { c.repeat = nil },
		// Traffic other than RTP does not keep a stream alive.
		"rtcp only":       func(c *camera) { c.repeat = frame(1, []byte{0x80, 200, 0, 0}) },
		"truncated frame": func(c *camera) { c.repeat, c.frames = nil, []byte{'$', 0, 1, 0, 0x80} },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCamera(t)
			script(c)
			c.start(t)
			began := time.Now()
			err := play(t, c, short, nil)
			if !errors.Is(err, ErrUnavailable) || time.Since(began) > 3*time.Second {
				t.Fatalf("error = %v after %v", err, time.Since(began))
			}
			checkSanitized(t, err, c)
		})
	}
}

// silentListener accepts connections and never answers the TLS handshake.
func silentListener(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		socket, err := listener.Accept()
		if err != nil {
			return
		}
		accepted <- struct{}{}
		_, _ = io.Copy(io.Discard, socket)
		_ = socket.Close()
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	return listener.Addr().String(), accepted
}

func TestHandshakeTimeoutAndCancel(t *testing.T) {
	_, pin := certificate(t)
	nothing := func([]byte) error { return nil }
	started := func(Track) error { t.Error("started"); return nil }

	address, _ := silentListener(t)
	short := limits{setup: 200 * time.Millisecond, idle: time.Second, teardown: time.Second}
	err := stream(context.Background(), address, pin, codeFile(t, testCode), short, started, nothing)
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("timeout error = %v", err)
	}

	address, accepted := silentListener(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-accepted; cancel() }()
	began := time.Now()
	err = stream(ctx, address, pin, codeFile(t, testCode), testLimits, started, nothing)
	if !errors.Is(err, context.Canceled) || time.Since(began) > 2*time.Second {
		t.Errorf("cancel error = %v after %v", err, time.Since(began))
	}
}

func TestCancel(t *testing.T) {
	for name, silent := range map[string]string{"setup": "SETUP", "media": ""} {
		t.Run(name, func(t *testing.T) {
			c := newCamera(t)
			c.silent, c.repeat = silent, nil
			c.frames = frame(0, rtp(96, 0))
			c.start(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			blocked := make(chan struct{})
			go func() {
				if silent != "" {
					<-c.stalled
				} else {
					<-blocked
					time.Sleep(20 * time.Millisecond) // let the read block
				}
				cancel()
			}()
			began := time.Now()
			err := stream(ctx, c.address, c.pin, codeFile(t, testCode), testLimits,
				func(Track) error { return nil }, func([]byte) error { close(blocked); return nil })
			if !errors.Is(err, context.Canceled) || time.Since(began) > 3*time.Second {
				t.Fatalf("error = %v after %v", err, time.Since(began))
			}
			if silent == "" {
				c.waitFor(t, "TEARDOWN")
			}
		})
	}
}

// Cancellation from a callback must stop delivery even when more packets are already buffered.
func TestCancelInCallback(t *testing.T) {
	for _, in := range []string{"start", "packet"} {
		t.Run(in, func(t *testing.T) {
			c := newCamera(t)
			c.frames = slices.Repeat(frame(0, rtp(96, 0)), 5)
			c.start(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			packets := 0
			err := stream(ctx, c.address, c.pin, codeFile(t, testCode), testLimits,
				func(Track) error {
					if in == "start" {
						cancel()
					}
					return nil
				},
				func([]byte) error { packets++; cancel(); return nil })
			if !errors.Is(err, context.Canceled) || in == "start" && packets != 0 || in == "packet" && packets != 1 {
				t.Fatalf("error = %v after %d packets", err, packets)
			}
			c.waitFor(t, "TEARDOWN")
		})
	}
}

func TestStartError(t *testing.T) {
	c := newCamera(t).start(t)
	err := stream(context.Background(), c.address, c.pin, codeFile(t, testCode), testLimits,
		func(Track) error { return errStop },
		func([]byte) error { t.Error("packet after failed start"); return nil })
	if !errors.Is(err, errStop) {
		t.Fatalf("error = %v", err)
	}
	c.waitFor(t, "TEARDOWN")
}

func TestConnectionLost(t *testing.T) {
	c := newCamera(t).start(t)
	err := play(t, c, testLimits, func([]byte) error { go c.stop(); return nil })
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v", err)
	}
	checkSanitized(t, err, c)
}

func TestInvalidConfiguration(t *testing.T) {
	_, pin := certificate(t)
	file := codeFile(t, testCode)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	start := func(Track) error { return nil }
	packet := func([]byte) error { return nil }

	for _, host := range []string{"", "printer.local", "8.8.8.8", "127.0.0.2", "127.1.0.1",
		"0.0.0.0", "localhost", "127.1", "127.0.0.01", "::ffff:127.0.0.1", "127.0.0.1:322", "169.254.1.1",
		"::1", "fd00::1",
		"::ffff:192.168.1.2", "192.168.1.2:322", "192.168.1.2/x", "u@192.168.1.2"} {
		if err := Stream(canceled, host, pin, file, start, packet); !errors.Is(err, ErrConfig) {
			t.Errorf("host %q: %v", host, err)
		}
	}
	// Accepted hosts get as far as the canceled context, so nothing is dialed; the pin stays mandatory for them.
	for _, host := range []string{"10.0.0.2", "172.16.0.2", "192.168.1.2", "127.0.0.1"} {
		if err := Stream(canceled, host, pin, file, start, packet); !errors.Is(err, context.Canceled) {
			t.Errorf("host %q: %v", host, err)
		}
		if err := Stream(canceled, host, "", file, start, packet); !errors.Is(err, ErrConfig) {
			t.Errorf("host %q without pin: %v", host, err)
		}
	}
	const host = "192.168.1.2"
	for name, err := range map[string]error{
		"no pin":       Stream(canceled, host, "", file, start, packet),
		"short pin":    Stream(canceled, host, "abcd", file, start, packet),
		"missing file": Stream(canceled, host, pin, file+".missing", start, packet),
		"empty code":   Stream(canceled, host, pin, codeFile(t, ""), start, packet),
		"no start":     Stream(canceled, host, pin, file, nil, packet),
		"no onPacket":  Stream(canceled, host, pin, file, start, nil),
	} {
		if !errors.Is(err, ErrConfig) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
