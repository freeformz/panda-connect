package rtsp

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxLine    = 4096 // also the read buffer, so a longer line cannot be buffered
	maxHeaders = 32
	maxBody    = 16 << 10
)

type response struct {
	status int
	cseq   int
	header map[string][]string // keyed by lower-case name
	body   []byte
}

// get returns a header that appears exactly once, or "".
func (r *response) get(name string) string {
	if values := r.header[name]; len(values) == 1 {
		return values[0]
	}
	return ""
}

// next reads either a reply or one interleaved frame. The payload is only valid until the following call.
func (s *session) next() (reply *response, from byte, payload []byte, err error) {
	first, err := s.reader.Peek(1)
	if err != nil {
		return nil, 0, nil, ioError(s.ctx)
	}
	if first[0] != '$' {
		reply, err = s.readResponse()
		return reply, 0, nil, err
	}
	var head [4]byte
	if _, err := io.ReadFull(s.reader, head[:]); err != nil {
		return nil, 0, nil, ioError(s.ctx)
	}
	payload = s.frame[:binary.BigEndian.Uint16(head[2:])]
	if _, err := io.ReadFull(s.reader, payload); err != nil {
		return nil, 0, nil, ioError(s.ctx)
	}
	return nil, head[1], payload, nil
}

// readLine returns one CRLF-terminated line of printable characters and tabs.
func (s *session) readLine() (string, error) {
	line, err := s.reader.ReadSlice('\n')
	if err != nil {
		if len(line) >= maxLine {
			return "", ErrProtocol
		}
		return "", ioError(s.ctx)
	}
	text, ok := strings.CutSuffix(string(line), "\r\n")
	if !ok || strings.ContainsFunc(text, func(r rune) bool { return r != '\t' && (r < ' ' || r == 0x7f) }) {
		return "", ErrProtocol
	}
	return text, nil
}

func (s *session) readResponse() (*response, error) {
	line, err := s.readLine()
	if err != nil {
		return nil, err
	}
	rest, ok := strings.CutPrefix(line, "RTSP/1.0 ")
	code, _, _ := strings.Cut(rest, " ")
	status, valid := number(code, 599)
	if !ok || !valid || len(code) != 3 || status < 100 {
		return nil, ErrProtocol
	}
	reply := &response{status: status, header: map[string][]string{}}
	for count := 0; ; count++ {
		line, err := s.readLine()
		if err != nil {
			return nil, err
		}
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		// Spaces in a name also rejects obsolete line folding.
		if !ok || count >= maxHeaders || name == "" || strings.ContainsAny(name, " \t") {
			return nil, ErrProtocol
		}
		name = strings.ToLower(name)
		reply.header[name] = append(reply.header[name], strings.Trim(value, " \t"))
	}
	if reply.cseq, ok = number(reply.get("cseq"), 1<<30); !ok {
		return nil, ErrProtocol
	}
	if len(reply.header["content-length"]) != 0 {
		length, ok := number(reply.get("content-length"), maxBody)
		if !ok {
			return nil, ErrProtocol
		}
		reply.body = make([]byte, length)
		if _, err := io.ReadFull(s.reader, reply.body); err != nil {
			return nil, ioError(s.ctx)
		}
	}
	return reply, nil
}

// number parses an unsigned decimal of at most limit.
func number(text string, limit int) (int, bool) {
	n, err := strconv.ParseUint(text, 10, 31)
	if err != nil || n > uint64(limit) {
		return 0, false
	}
	return int(n), true
}

// token reports whether text is a short name that is safe to reflect in a request.
func token(text string) bool {
	unsafe := func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("-_.=+$", r))
	}
	return text != "" && text != "." && text != ".." && len(text) <= 128 && !strings.ContainsFunc(text, unsafe)
}

// parseSession splits a Session header into its identifier and timeout, which defaults to RFC 2326's 60 seconds.
func parseSession(header string) (string, time.Duration, bool) {
	id, parameter, found := strings.Cut(header, ";")
	seconds := 60
	if found {
		value, ok := strings.CutPrefix(strings.TrimSpace(parameter), "timeout=")
		if !ok {
			return "", 0, false
		}
		if seconds, ok = number(value, 3600); !ok || seconds == 0 {
			return "", 0, false
		}
	}
	return id, time.Duration(seconds) * time.Second, token(id)
}

// interleaved reports whether the camera accepted TCP transport on the requested channels, which it must name once.
func interleaved(transport string) bool {
	parameters := strings.Split(transport, ";")
	channels := 0
	for _, parameter := range parameters[1:] {
		name, value, _ := strings.Cut(parameter, "=")
		if strings.EqualFold(strings.Trim(name, " \t"), "interleaved") {
			if strings.Trim(value, " \t") != "0-1" {
				return false
			}
			channels++
		}
	}
	return strings.Trim(parameters[0], " \t") == "RTP/AVP/TCP" && channels == 1
}

// challenge is the one Digest challenge of a session.
type challenge struct {
	realm, nonce, opaque string
	algorithm, qop       bool // whether algorithm=MD5 was named and qop=auth is in use
	count                uint32
}

// parseChallenge returns the only usable Digest challenge (MD5, with no qop or qop=auth), or nil.
func parseChallenge(headers []string) *challenge {
	var found *challenge
	for _, header := range headers {
		scheme, rest, _ := strings.Cut(header, " ")
		if !strings.EqualFold(scheme, "Digest") {
			continue
		}
		p, ok := parameters(rest)
		if !ok || found != nil || p["realm"] == "" || p["nonce"] == "" {
			return nil
		}
		algorithm, hasAlgorithm := p["algorithm"]
		qop, hasQOP := p["qop"]
		if hasAlgorithm && !strings.EqualFold(algorithm, "MD5") {
			return nil
		}
		isAuth := func(value string) bool { return strings.TrimSpace(value) == "auth" }
		if hasQOP && !slices.ContainsFunc(strings.Split(qop, ","), isAuth) {
			return nil
		}
		found = &challenge{realm: p["realm"], nonce: p["nonce"], opaque: p["opaque"],
			algorithm: hasAlgorithm, qop: hasQOP}
	}
	return found
}

// parameters parses comma-separated name=value pairs. Values are echoed back, so escapes and non-ASCII are rejected.
func parameters(text string) (map[string]string, bool) {
	if strings.ContainsFunc(text, func(r rune) bool { return r == '\\' || r > '~' }) {
		return nil, false
	}
	result := map[string]string{}
	for text = strings.TrimSpace(text); text != ""; {
		name, rest, ok := strings.Cut(text, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		if _, duplicate := result[name]; !ok || !token(name) || duplicate {
			return nil, false
		}
		var value string
		if quoted, isQuoted := strings.CutPrefix(rest, `"`); isQuoted {
			if value, rest, ok = strings.Cut(quoted, `"`); !ok {
				return nil, false
			}
			rest = strings.TrimSpace(rest)
			if rest != "" && !strings.HasPrefix(rest, ",") {
				return nil, false
			}
			rest = strings.TrimPrefix(rest, ",")
		} else {
			value, rest, _ = strings.Cut(rest, ",")
			value = strings.TrimSpace(value)
			if strings.Contains(value, `"`) {
				return nil, false
			}
		}
		result[name] = value
		text = strings.TrimSpace(rest)
	}
	return result, true
}

func (c *challenge) authorize(method, url, code string) string {
	const username = "bblp"
	hash := func(parts ...string) string {
		sum := md5.Sum([]byte(strings.Join(parts, ":")))
		return hex.EncodeToString(sum[:])
	}
	user, target := hash(username, c.realm, code), hash(method, url)
	header := `Digest username="` + username + `", realm="` + c.realm + `", nonce="` + c.nonce + `", uri="` + url + `"`
	if c.qop {
		c.count++
		count := hex.EncodeToString(binary.BigEndian.AppendUint32(nil, c.count))
		cnonce := rand.Text()
		header += `, qop=auth, nc=` + count + `, cnonce="` + cnonce + `", response="` +
			hash(user, c.nonce, count, cnonce, "auth", target) + `"`
	} else {
		header += `, response="` + hash(user, c.nonce, target) + `"`
	}
	if c.algorithm {
		header += `, algorithm=MD5`
	}
	if c.opaque != "" {
		header += `, opaque="` + c.opaque + `"`
	}
	return header
}
