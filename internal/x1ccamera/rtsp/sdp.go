package rtsp

import (
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"
)

const (
	maxSDPLines       = 128
	maxParameterSets  = 8
	maxParameterBytes = 1024
)

// parseSDP accepts a description with exactly one media section, carrying H.264 over one dynamic payload type, and
// returns it with its unvalidated a=control value.
func parseSDP(body []byte) (Track, string, error) {
	lines := strings.Split(strings.TrimRight(string(body), "\r\n"), "\n")
	if len(lines) > maxSDPLines || strings.TrimSuffix(lines[0], "\r") != "v=0" {
		return Track{}, "", ErrProtocol
	}
	var track Track
	var control, payload string
	var media, h264, format, controlled bool
	for _, line := range lines[1:] {
		line = strings.TrimSuffix(line, "\r")
		if description, ok := strings.CutPrefix(line, "m="); ok {
			fields := strings.Fields(description)
			if media || len(fields) != 4 || fields[0] != "video" || fields[2] != "RTP/AVP" {
				return Track{}, "", ErrProtocol
			}
			n, ok := number(fields[3], 127)
			if !ok || n < 96 {
				return Track{}, "", ErrProtocol
			}
			media, payload, track.PayloadType = true, strconv.Itoa(n), uint8(n)
			continue
		}
		if !media {
			continue // session-level lines cannot redirect the stream
		}
		if value, ok := strings.CutPrefix(line, "a=control:"); ok {
			if controlled {
				return Track{}, "", ErrProtocol
			}
			control, controlled = value, true
		} else if value, ok := strings.CutPrefix(line, "a=rtpmap:"+payload+" "); ok {
			if h264 || !strings.EqualFold(value, "H264/90000") {
				return Track{}, "", ErrProtocol
			}
			h264 = true
		} else if value, ok := strings.CutPrefix(line, "a=fmtp:"+payload+" "); ok {
			if format {
				return Track{}, "", ErrProtocol
			}
			format = true
			if track.ParameterSets, ok = parameterSets(value); !ok {
				return Track{}, "", ErrProtocol
			}
		}
	}
	if !h264 {
		return Track{}, "", ErrProtocol
	}
	return track, control, nil
}

// parameterSets decodes sprop-parameter-sets from an fmtp value, if it has one.
func parameterSets(format string) ([][]byte, bool) {
	var sets [][]byte
	for _, parameter := range strings.Split(format, ";") {
		name, value, _ := strings.Cut(strings.TrimSpace(parameter), "=")
		if !strings.EqualFold(name, "sprop-parameter-sets") {
			continue
		}
		encoded := strings.Split(value, ",")
		if sets != nil || len(encoded) > maxParameterSets {
			return nil, false
		}
		for _, text := range encoded {
			set, err := base64.StdEncoding.DecodeString(text)
			// The forbidden bit must be clear and the NAL type an SPS (7) or PPS (8).
			if err != nil || len(set) == 0 || len(set) > maxParameterBytes || set[0]&0x80 != 0 ||
				set[0]&0x1f != 7 && set[0]&0x1f != 8 {
				return nil, false
			}
			sets = append(sets, set)
		}
	}
	return sets, true
}

// controlURL resolves a=control to a URL below the fixed stream URL. Only a single safe path segment is taken from the
// camera, so a description cannot name another host or path.
func (s *session) controlURL(control string) (string, bool) {
	if control == "" || control == "*" {
		return s.url, true
	}
	segment := control
	if strings.Contains(control, "://") {
		u, err := url.Parse(control)
		base, baseErr := url.Parse(s.url)
		if err != nil || baseErr != nil || u.Scheme != "rtsp" && u.Scheme != "rtsps" || u.User != nil ||
			u.RawQuery != "" || u.Fragment != "" || u.Host != base.Host && u.Host != base.Hostname() {
			return "", false
		}
		rest, ok := strings.CutPrefix(u.Path, path+"/")
		if !ok {
			return "", false
		}
		segment = rest
	}
	if !token(segment) {
		return "", false
	}
	return s.url + "/" + segment, true
}
