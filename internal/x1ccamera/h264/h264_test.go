package h264

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"testing"
)

// All NAL units are synthetic: parameter sets and slices hold only the leading fields that the package reads, followed
// by arbitrary bytes. Unless named otherwise they use parameter set ID 0.
var (
	sps1  = []byte{0x67, 0x64, 0x00, 0x1f, 0xaa}
	sps2  = []byte{0x67, 0x4d, 0x00, 0x28, 0xbb}
	pps1  = []byte{0x68, 0xce, 0x01}
	pps2  = []byte{0x68, 0xce, 0x02}
	sei   = []byte{0x06, 0x05, 0x80}
	aud   = []byte{0x09, 0xf0}
	idr   = []byte{0x65, 0x88, 0x80, 2, 3, 4, 5, 6}
	delta = []byte{0x41, 0x9a, 7, 8, 9, 10}
	// Second slices of a picture: first_mb_in_slice is 1.
	idrTail   = slice(0x65, 1, 7, 0)
	deltaTail = slice(0x41, 1, 5, 0)
)

// expGolomb encodes values as ue(v), followed by a one bit.
func expGolomb(values ...uint64) []byte {
	var b []byte
	n := 0
	put := func(bit uint64) {
		if n%8 == 0 {
			b = append(b, 0)
		}
		b[n/8] |= byte(bit) << (7 - n%8)
		n++
	}
	for _, v := range values {
		length := bits.Len64(v + 1)
		for range length - 1 {
			put(0)
		}
		for i := length - 1; i >= 0; i-- {
			put((v + 1) >> i & 1)
		}
	}
	put(1)
	return b
}

func spsID(id uint64) []byte { return append([]byte{0x67, 0x64, 0x00, 0x1f}, expGolomb(id)...) }

func ppsID(id, sps uint64) []byte { return append([]byte{0x68}, expGolomb(id, sps)...) }

func slice(header byte, firstMB, sliceType, pps uint64) []byte {
	return append([]byte{header}, expGolomb(firstMB, sliceType, pps)...)
}

const payloadType = 96

type sender struct {
	t         *testing.T
	d         *Decoder
	sequence  uint16
	timestamp uint32
	ssrc      uint32
}

func newSender(t *testing.T, sets ...[]byte) *sender {
	t.Helper()
	d, err := New(payloadType, sets)
	if err != nil {
		t.Fatal(err)
	}
	return &sender{t: t, d: d, sequence: 100, timestamp: 9000, ssrc: 0x01020304}
}

// synced returns a sender whose decoder has SDP parameter sets and has returned a key unit.
func synced(t *testing.T) *sender {
	t.Helper()
	s := newSender(t, sps1, pps1)
	s.wantKey(sps1, pps1, idr)
	return s
}

func rtp(marker bool, pt uint8, sequence uint16, timestamp, ssrc uint32, payload []byte) []byte {
	if marker {
		pt |= 0x80
	}
	p := []byte{0x80, pt}
	p = binary.BigEndian.AppendUint16(p, sequence)
	p = binary.BigEndian.AppendUint32(p, timestamp)
	p = binary.BigEndian.AppendUint32(p, ssrc)
	return append(p, payload...)
}

// next returns the next packet in the stream without pushing it.
func (s *sender) next(marker bool, payload []byte) []byte {
	s.sequence++
	return rtp(marker, payloadType, s.sequence, s.timestamp, s.ssrc, payload)
}

func (s *sender) push(marker bool, payload []byte) (Unit, bool) {
	return s.d.Push(s.next(marker, payload))
}

// more sends a packet that must not complete a unit.
func (s *sender) more(payload []byte) {
	s.t.Helper()
	if unit, ok := s.push(false, payload); ok {
		s.t.Fatalf("unexpected unit %x", unit.Data)
	}
}

// end sends the last packet of an access unit and advances the timestamp.
func (s *sender) end(payload []byte) (Unit, bool) {
	unit, ok := s.push(true, payload)
	s.timestamp += 3000
	return unit, ok
}

func (s *sender) drop(payload []byte) {
	s.t.Helper()
	if unit, ok := s.end(payload); ok {
		s.t.Fatalf("unit not dropped: %x", unit.Data)
	}
}

func (s *sender) want(payload []byte, key bool, nals ...[]byte) Unit {
	s.t.Helper()
	timestamp := s.timestamp
	unit, ok := s.end(payload)
	if !ok {
		s.t.Fatal("no unit")
	}
	if want := annexB(nals...); !bytes.Equal(unit.Data, want) || unit.Key != key || unit.Timestamp != timestamp {
		s.t.Fatalf("unit = %x key=%v ts=%d, want %x key=%v ts=%d",
			unit.Data, unit.Key, unit.Timestamp, want, key, timestamp)
	}
	return unit
}

// wantKey sends a single-packet IDR picture and expects a key unit made of nals.
func (s *sender) wantKey(nals ...[]byte) {
	s.t.Helper()
	s.want(idr, true, nals...)
}

func (s *sender) wantDelta() {
	s.t.Helper()
	s.want(delta, false, delta)
}

// wantResync checks that deltas are dropped until an IDR picture arrives.
func (s *sender) wantResync() {
	s.t.Helper()
	s.drop(delta)
	s.wantKey(sps1, pps1, idr)
	s.wantDelta()
}

func annexB(nals ...[]byte) []byte {
	var b []byte
	for _, nal := range nals {
		b = append(append(b, 0, 0, 0, 1), nal...)
	}
	return b
}

func stapA(nals ...[]byte) []byte {
	p := []byte{0x78}
	for _, nal := range nals {
		p = append(binary.BigEndian.AppendUint16(p, uint16(len(nal))), nal...)
	}
	return p
}

// fuA splits nal into fragments of at most size payload bytes.
func fuA(nal []byte, size int) [][]byte {
	var fragments [][]byte
	for body, first := nal[1:], true; len(body) > 0; first = false {
		n := min(size, len(body))
		header := nal[0] & 0x1f
		if first {
			header |= 0x80
		}
		if n == len(body) {
			header |= 0x40
		}
		fragments = append(fragments, append([]byte{nal[0]&0xe0 | typeFUA, header}, body[:n]...))
		body = body[n:]
	}
	return fragments
}

func large(header byte, length int) []byte {
	nal := bytes.Repeat([]byte{0x80}, length)
	nal[0], nal[1] = header, 0x88 // In a slice: macroblock 0 and PPS 0.
	return nal
}

func (s *sender) fragmented(nal []byte, size int) (Unit, bool) {
	s.t.Helper()
	fragments := fuA(nal, size)
	for _, fragment := range fragments[:len(fragments)-1] {
		s.more(fragment)
	}
	return s.end(fragments[len(fragments)-1])
}

func TestNew(t *testing.T) {
	tests := map[string]struct {
		pt   uint8
		sets [][]byte
		ok   bool
	}{
		"none":          {96, nil, true},
		"sdp":           {127, [][]byte{sps1, pps1}, true},
		"static type":   {95, nil, false},
		"type too big":  {128, nil, false},
		"empty set":     {96, [][]byte{{}}, false},
		"slice as set":  {96, [][]byte{idr}, false},
		"forbidden bit": {96, [][]byte{{0xe7, 1, 2, 3}}, false},
		"short SPS":     {96, [][]byte{{0x67, 1, 2}}, false},
		"short PPS":     {96, [][]byte{{0x68}}, false},
		"start code":    {96, [][]byte{{0x68, 0, 0, 1, 0x65}}, false},
		"large set":     {96, [][]byte{large(0x67, maxSetBytes+1)}, false},
		"largest set":   {96, [][]byte{large(0x67, maxSetBytes)}, true},
		"repeated sets": {96, repeat(sps1, maxSets+1), true},
		"too many SPS":  {96, spsRange(maxSets + 1), false},
		"too many PPS":  {96, ppsRange(maxSets + 1), false},
		"most sets":     {96, append(spsRange(maxSets), ppsRange(maxSets)...), true},
		"largest IDs":   {96, [][]byte{spsID(31), ppsID(255, 31)}, true},
		"SPS ID":        {96, [][]byte{spsID(32)}, false},
		"PPS ID":        {96, [][]byte{ppsID(256, 0)}, false},
		"PPS SPS ID":    {96, [][]byte{ppsID(0, 32)}, false},
		"SPS no ID":     {96, [][]byte{{0x67, 1, 2, 3}}, false},
		"truncated ID":  {96, [][]byte{{0x68, 0x01}}, false},
		"endless ID":    {96, [][]byte{{0x68, 0, 0, 3, 0, 0, 3, 0, 0, 3, 0, 0, 3, 0x80}}, false},
	}
	for name, test := range tests {
		if _, err := New(test.pt, test.sets); (err == nil) != test.ok {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func repeat(nal []byte, n int) [][]byte {
	sets := make([][]byte, n)
	for i := range sets {
		sets[i] = nal
	}
	return sets
}

func spsRange(n int) [][]byte {
	sets := make([][]byte, n)
	for i := range sets {
		sets[i] = spsID(uint64(i))
	}
	return sets
}

func ppsRange(n int) [][]byte {
	sets := make([][]byte, n)
	for i := range sets {
		sets[i] = ppsID(uint64(i), 0)
	}
	return sets
}

func TestNewCopiesParameterSets(t *testing.T) {
	sps, pps := bytes.Clone(sps1), bytes.Clone(pps1)
	s := newSender(t, sps, pps)
	clear(sps)
	clear(pps)
	s.wantKey(sps1, pps1, idr)
}

func TestSingleNALWaitsForIDR(t *testing.T) {
	s := newSender(t, sps1, pps1)
	s.drop(delta)
	s.wantKey(sps1, pps1, idr)
	s.wantDelta()
}

func TestInBandParameterSets(t *testing.T) {
	s := newSender(t, sps1, pps1)
	s.want(stapA(sps2, pps2, idr), true, sps2, pps2, idr)
	// A later bare IDR uses the latest sets.
	s.wantKey(sps2, pps2, idr)
	// One type alone replaces only that type, and order is restored.
	s.more(pps1)
	s.want(idr, true, sps2, pps1, idr)
	// A repeated set in a delta unit stays there.
	s.more(pps1)
	s.want(delta, false, pps1, delta)
}

func TestParameterSetsWithOwnMarker(t *testing.T) {
	s := newSender(t)
	for _, set := range [][]byte{sps1, pps1} {
		if unit, ok := s.push(true, set); ok {
			t.Fatalf("unit without picture: %x", unit.Data)
		}
	}
	s.wantKey(sps1, pps1, idr)
	s.drop(sei)
	s.wantDelta()
}

func TestKeyNeedsParameterSets(t *testing.T) {
	for _, sets := range [][][]byte{nil, {sps1}, {pps1}} {
		s := newSender(t, sets...)
		s.drop(idr)
		s.drop(delta)
		s.want(stapA(sps1, pps1, idr), true, sps1, pps1, idr)
	}
}

func TestDelimiterStaysFirst(t *testing.T) {
	s := newSender(t, sps1, pps1)
	s.want(stapA(aud, sei, idr), true, aud, sps1, pps1, sei, idr)
	s.want(stapA(aud, delta, deltaTail), false, aud, delta, deltaTail)
}

func TestMultiSliceAndFragments(t *testing.T) {
	s := newSender(t)
	s.more(stapA(sps1, pps1))
	s.more(sei)
	for _, fragment := range fuA(idr, 3) {
		s.more(fragment)
	}
	s.want(idrTail, true, sps1, pps1, sei, idr, idrTail)
	if _, ok := s.fragmented(delta, 1); !ok {
		t.Fatal("no fragmented unit")
	}
}

func TestSequenceAndTimestampWrap(t *testing.T) {
	s := newSender(t, sps1, pps1)
	s.sequence, s.timestamp = 0xfffd, 0xffffffff-1000
	if unit, ok := s.fragmented(idr, 2); !ok || unit.Timestamp != 0xffffffff-1000 {
		t.Fatalf("unit = %+v, %v", unit, ok)
	}
	s.wantDelta()
	if s.sequence > 100 || s.timestamp > 10000 {
		t.Fatal("test did not wrap")
	}
}

func TestOptionalHeaderFields(t *testing.T) {
	s := newSender(t, sps1, pps1)
	p := s.next(true, nil)
	p[0] |= 0x20 | 0x10 | 2                // Padding, extension and two CSRCs.
	p = append(p, 1, 1, 1, 1, 2, 2, 2, 2)  // CSRCs.
	p = append(p, 0xbe, 0xde, 0, 1)        // Extension header for one word.
	p = append(p, 3, 3, 3, 3)              // Extension word.
	p = append(append(p, idr...), 0, 0, 3) // Payload and padding.
	unit, ok := s.d.Push(p)
	if !ok || !bytes.Equal(unit.Data, annexB(sps1, pps1, idr)) {
		t.Fatalf("unit = %x, %v", unit.Data, ok)
	}
}

func TestOwnedData(t *testing.T) {
	s := newSender(t)
	var units []Unit
	for _, payload := range [][]byte{stapA(sps1, pps1, idr), delta} {
		p := s.next(true, payload)
		unit, ok := s.d.Push(p)
		if !ok {
			t.Fatal("no unit")
		}
		clear(p)
		units = append(units, unit)
	}
	s.want(stapA(sps2, pps2, idr), true, sps2, pps2, idr)
	s.want(delta, false, delta)
	if !bytes.Equal(units[0].Data, annexB(sps1, pps1, idr)) || !bytes.Equal(units[1].Data, annexB(delta)) {
		t.Fatalf("earlier units changed: %x %x", units[0].Data, units[1].Data)
	}
}

func TestDiscontinuities(t *testing.T) {
	tests := map[string]func(s *sender){
		"lost picture": func(s *sender) { s.sequence++ },
		"duplicate": func(s *sender) {
			p := s.next(false, sei)
			s.d.Push(p)
			s.d.Push(p)
		},
		"reordered":  func(s *sender) { s.sequence -= 5 },
		"new source": func(s *sender) { s.ssrc++ },
		"missing marker": func(s *sender) {
			s.more(delta)
			s.timestamp += 3000
		},
		"lost FU start": func(s *sender) {
			f := fuA(delta, 2)
			s.sequence++
			s.more(f[1])
			s.drop(f[2])
		},
		"lost FU middle": func(s *sender) {
			f := fuA(delta, 2)
			s.more(f[0])
			s.sequence++
			s.drop(f[2])
		},
		"lost FU end": func(s *sender) {
			s.more(fuA(delta, 2)[0])
			s.sequence++
			s.timestamp += 3000
		},
		"lost first slice": func(s *sender) {
			s.sequence++
			s.drop(idrTail)
		},
		"lost first fragmented slice": func(s *sender) {
			s.sequence++
			if unit, ok := s.fragmented(idrTail, 1); ok {
				s.t.Fatalf("partial picture: %x", unit.Data)
			}
		},
	}
	for name, damage := range tests {
		t.Run(name, func(t *testing.T) {
			s := synced(t)
			damage(s)
			s.wantResync()
		})
	}
}

func TestIDRRightAfterGap(t *testing.T) {
	s := synced(t)
	s.more(fuA(delta, 2)[0])
	s.sequence++
	s.timestamp += 3000
	s.drop(idr) // What was lost may have been ahead of it.
	s.wantKey(sps1, pps1, idr)
	s.wantDelta()
}

func TestJoinMidPicture(t *testing.T) {
	s := newSender(t, sps1, pps1)
	s.drop(idrTail)
	s.wantKey(sps1, pps1, idr)
}

func TestNewSourceForgetsInBandSets(t *testing.T) {
	s := newSender(t, sps1, pps1)
	s.want(stapA(sps2, pps2, idr), true, sps2, pps2, idr)
	s.ssrc++
	s.drop(idr)
	s.wantKey(sps1, pps1, idr)
}

func TestParameterSetChangeNeedsIDR(t *testing.T) {
	tests := map[string]struct {
		send func(s *sender)
		sets [][]byte // Expected ahead of the next IDR.
	}{
		"own marker": {func(s *sender) { s.drop(pps2) }, [][]byte{sps1, pps2}},
		"new PPS ID": {func(s *sender) { s.drop(ppsID(1, 0)) }, [][]byte{sps1, pps1, ppsID(1, 0)}},
		"new SPS":    {func(s *sender) { s.drop(sps2) }, [][]byte{sps2, pps1}},
		"in delta":   {func(s *sender) { s.drop(stapA(pps2, delta)) }, [][]byte{sps1, pps2}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := synced(t)
			test.send(s)
			s.drop(delta)
			s.wantKey(append(test.sets, idr)...)
			s.wantDelta()
		})
	}
}

func TestRepeatedSetsKeepSync(t *testing.T) {
	s := synced(t)
	s.drop(sps1)
	s.drop(stapA(sps1, pps1))
	s.wantDelta()
	s.want(stapA(sps1, pps1, delta), false, sps1, pps1, delta)
}

func TestParameterSetsByID(t *testing.T) {
	pps3, sps3 := ppsID(3, 0), spsID(3)
	idr3, delta3 := slice(0x65, 0, 7, 3), slice(0x41, 0, 5, 3)

	// Two PPS received separately are both kept, and a slice may refer to either.
	s := newSender(t)
	s.drop(stapA(sps1, pps1))
	s.drop(pps3)
	s.wantKey(sps1, pps1, pps3, idr)
	s.want(delta3, false, delta3)
	// An update to one does not remove the other, whether it came from the stream or New.
	for _, s := range []*sender{s, newSender(t, sps1, pps1, pps3)} {
		s.want(stapA(pps2, idr3), true, sps1, pps2, pps3, idr3)
		s.wantKey(sps1, pps2, pps3, idr)
	}

	// SPS are kept by ID too, and each PPS needs its own.
	s = newSender(t, sps1, pps1, ppsID(3, 3))
	s.wantKey(sps1, pps1, idr) // The PPS without its SPS is left out.
	s.drop(idr3)
	s.drop(delta)
	s.want(stapA(sps3, idr3), true, sps1, sps3, pps1, ppsID(3, 3), idr3)
}

func TestUnknownReferenceDropped(t *testing.T) {
	for _, picture := range [][]byte{slice(0x65, 0, 7, 1), slice(0x41, 0, 5, 1)} {
		s := synced(t)
		s.drop(picture)
		s.drop(delta)
		s.wantKey(sps1, pps1, idr)
	}
}

func TestEmulationPreventionBeforeID(t *testing.T) {
	// Zero constraint flags and level before the ID, and a zero profile, constraint flags and level.
	for _, sps := range [][]byte{{0x67, 0x42, 0, 0, 3, 0x80}, {0x67, 0, 0, 3, 0, 0x80}} {
		newSender(t, sps, pps1).wantKey(sps, pps1, idr)
	}
}

func TestInvalidPacketDropsRestOfUnit(t *testing.T) {
	// A STAP-A with new sets and a truncated third NAL unit, ahead of the IDR picture they belong to.
	broken := append(stapA(sps2, pps2), 0, 9, 0x06)
	s := synced(t)
	s.more(broken)
	s.more(fuA(idr, 3)[0])
	s.drop(idr)
	s.wantKey(sps1, pps1, idr)

	// Without a marker, a new timestamp ends the damaged unit.
	s.more(broken)
	s.timestamp += 3000
	s.wantKey(sps1, pps1, idr)

	// An unreadable packet damages the unit too, although it may not have used a sequence number.
	s.more(stapA(sps2, pps2))
	s.d.Push(nil)
	s.drop(idr)
	s.wantKey(sps1, pps1, idr)

	// Bad framing on the last packet of a unit does not cost the next one.
	p := s.next(true, delta)
	p[0] |= 0x20
	p = append(p, 0)
	if _, ok := s.d.Push(p); ok {
		t.Fatal("accepted zero padding")
	}
	s.timestamp += 3000
	s.wantKey(sps1, pps1, idr)
}

// Sets learned only from the stream are not attached to pictures after a loss that may have replaced them.
func TestLossForgetsInBandSets(t *testing.T) {
	losses := map[string]func(s *sender){
		"gap": func(s *sender) {
			s.sequence++
			s.drop(idr)
		},
		"invalid packet": func(s *sender) { s.drop([]byte{0x78}) },
		"invalid unit":   func(s *sender) { s.drop([]byte{0x42, 0x80}) },
		"missing marker": func(s *sender) {
			s.more(delta)
			s.timestamp += 3000
		},
		"too many IDs": func(s *sender) { s.drop(stapA(spsRange(maxSets + 1)...)) },
	}
	for name, lose := range losses {
		t.Run(name, func(t *testing.T) {
			// All in band.
			s := newSender(t)
			s.want(stapA(sps1, pps1, idr), true, sps1, pps1, idr)
			lose(s)
			s.drop(idr)
			s.drop(delta)
			s.want(stapA(sps1, pps1, idr), true, sps1, pps1, idr)

			// An update over the SDP sets: neither version can be trusted.
			s = newSender(t, sps1, pps1)
			s.want(stapA(pps2, idr), true, sps1, pps2, idr)
			lose(s)
			s.drop(idr)
			s.drop(pps2)
			s.wantKey(sps1, pps2, idr)

			// The SPS from the SDP stays, the PPS from the stream does not.
			s = newSender(t, sps1)
			s.want(stapA(pps1, idr), true, sps1, pps1, idr)
			lose(s)
			s.drop(idr)
			s.want(stapA(pps1, idr), true, sps1, pps1, idr)

			// Nothing to forget with SDP sets, even when the stream repeats them.
			s = synced(t)
			s.want(stapA(sps1, pps1, idr), true, sps1, pps1, idr)
			lose(s)
			s.wantKey(sps1, pps1, idr)
		})
	}
}

func TestLostSetsAheadOfIDR(t *testing.T) {
	s := synced(t)
	s.sequence++ // The STAP-A with new sets is lost.
	s.drop(idr)
	s.wantKey(sps1, pps1, idr) // Recovery with the SDP sets.
}

func TestOtherPayloadTypeIgnored(t *testing.T) {
	s := synced(t)
	f := fuA(delta, 3)
	s.more(f[0])
	other := func(payload []byte) []byte { return rtp(true, payloadType+1, 7, 7, 7, payload) }
	padded := other(idr)
	padded[0] |= 0x20
	extended := other(nil)
	extended[0] |= 0x10
	for _, p := range [][]byte{other(idr), other(nil), append(padded, 0), extended} {
		if _, ok := s.d.Push(p); ok {
			t.Fatal("accepted another payload type")
		}
	}
	s.want(f[1], false, delta)
}

func TestMalformedPackets(t *testing.T) {
	start := fuA(delta, 2)[0]
	// Each packet list follows a key unit in the same stream; the last packet completes an access unit.
	payloads := map[string][][]byte{
		"forbidden bit":         {{0xc1, 0x80}},
		"reserved type 0":       {{0x00, 0x80}},
		"data partition":        {{0x42, 0x80}},
		"reserved type 23":      {{0x17, 0x80}},
		"STAP-B":                {{0x19, 0, 0, 0, 1, 0x41}},
		"MTAP16":                {{0x1a, 0x80}},
		"FU-B":                  {{0x1d, 0x81, 0, 0}},
		"header only slice":     {{0x41}},
		"start code in NAL":     {{0x41, 0x80, 0, 0, 1, 0x65}},
		"split start code":      {{0x5c, 0x81, 0x80, 0}, {0x5c, 0x41, 0, 1}},
		"empty STAP-A":          {{0x78}},
		"STAP-A short size":     {{0x78, 0}},
		"STAP-A zero size":      {{0x78, 0, 0}},
		"STAP-A overrun":        {{0x78, 0, 9, 0x41, 0x80}},
		"STAP-A trailing byte":  {append(stapA(delta), 0)},
		"STAP-A nested":         {stapA(stapA(delta))},
		"STAP-A forbidden bit":  {stapA([]byte{0xc1, 0x80})},
		"FU-A too short":        {{0x5c, 0x81}},
		"FU-A start and end":    {{0x5c, 0xc1, 0x80}},
		"FU-A no start":         {{0x5c, 0x41, 0x80}},
		"FU-A double start":     {start, start},
		"FU-A type changes":     {start, {0x5c, 0x45, 0x80}},
		"FU-A NRI changes":      {start, {0x3c, 0x41, 0x80}},
		"FU-A forbidden bit":    {start, {0xdc, 0x41, 0x80}},
		"FU-A marker unended":   {start},
		"FU-A interrupted":      {start, delta},
		"FU-A of STAP-A":        {{0x5c, 0x98, 0x80}, {0x5c, 0x58, 0x80}},
		"mixed IDR and delta":   {stapA(delta, idrTail)},
		"short in-band SPS":     {stapA([]byte{0x67, 1}, delta)},
		"short in-band PPS":     {stapA([]byte{0x68}, delta)},
		"large in-band SPS":     {stapA(large(0x67, maxSetBytes+1), delta)},
		"too many in-band SPS":  {stapA(append(spsRange(maxSets+1), delta)...)},
		"too many in-band PPS":  {stapA(append(ppsRange(maxSets+1), delta)...)},
		"invalid SPS ID":        {stapA(spsID(32), delta)},
		"invalid PPS ID":        {stapA(ppsID(256, 0), delta)},
		"invalid slice PPS ID":  {slice(0x41, 0, 5, 256)},
		"truncated slice":       {{0x41, 0x80}},
		"too many NAL units":    {stapA(append(repeat(sei, maxNALs), delta)...)},
		"too many across STAPs": {stapA(repeat(sei, maxNALs)...), delta},
	}
	for name, list := range payloads {
		t.Run(name, func(t *testing.T) {
			s := synced(t)
			for _, payload := range list[:len(list)-1] {
				s.more(payload)
			}
			s.drop(list[len(list)-1])
			s.wantResync()
		})
	}

	// Each of these damages a packet that would otherwise be a valid delta unit.
	framing := map[string]func(p []byte) []byte{
		"empty":            func([]byte) []byte { return nil },
		"short header":     func(p []byte) []byte { return p[:11] },
		"version":          func(p []byte) []byte { p[0] = 0x40; return p },
		"no payload":       func(p []byte) []byte { return p[:12] },
		"CSRC overrun":     func(p []byte) []byte { p[0] |= 15; return p },
		"extension header": func(p []byte) []byte { p[0] |= 0x10; return p[:14] },
		"extension length": func(p []byte) []byte { p[0] |= 0x10; p[14], p[15] = 0xff, 0xff; return p },
		"zero padding":     func(p []byte) []byte { p[0] |= 0x20; return append(p, 0) },
		"padding overrun":  func(p []byte) []byte { p[0] |= 0x20; return append(p, 255) },
		"only padding":     func(p []byte) []byte { p[0] |= 0x20; p = p[:13]; p[12] = 1; return p },
	}
	for name, damage := range framing {
		t.Run(name, func(t *testing.T) {
			s := synced(t)
			if unit, ok := s.d.Push(damage(s.next(true, delta))); ok {
				t.Fatalf("accepted: %x", unit.Data)
			}
			s.timestamp += 3000
			s.wantResync()
		})
	}
}

func TestUnitSizeLimit(t *testing.T) {
	overhead := len(annexB(sps1, pps1)) + len(startCode)
	s := newSender(t, sps1, pps1)
	unit, ok := s.fragmented(large(0x65, MaxUnitBytes-overhead), 60000)
	if !ok || len(unit.Data) != MaxUnitBytes {
		t.Fatalf("largest key unit: %d, %v", len(unit.Data), ok)
	}
	// The picture fits, but not once the parameter sets are added.
	if _, ok := s.fragmented(large(0x65, MaxUnitBytes-overhead+1), 60000); ok {
		t.Fatal("key unit over the limit with parameter sets")
	}
	s.wantResync()
	unit, ok = s.fragmented(large(0x41, MaxUnitBytes-len(startCode)), 60000)
	if !ok || len(unit.Data) != MaxUnitBytes {
		t.Fatalf("largest delta unit: %d, %v", len(unit.Data), ok)
	}

	// Each list ends with the packet that exceeds the limit: in a fragment, a new NAL unit and a STAP-A.
	for _, payloads := range [][][]byte{
		fuA(large(0x41, MaxUnitBytes-len(startCode)+1), 60000),
		append(fuA(large(0x41, MaxUnitBytes-len(startCode)), 60000), deltaTail),
		append(repeat(large(0x41, 60000), 8), stapA(large(0x41, 30000), large(0x41, 30000))),
	} {
		for _, payload := range payloads[:len(payloads)-1] {
			s.more(payload)
		}
		s.drop(payloads[len(payloads)-1])
		s.wantResync()
	}
	if cap(s.d.buf) != MaxUnitBytes || cap(s.d.nals) != maxNALs {
		t.Fatalf("buffers grew: %d, %d", cap(s.d.buf), cap(s.d.nals))
	}
}

// FuzzPush feeds arbitrary packets, each prefixed by its length, and checks the bounds and unit guarantees.
func FuzzPush(f *testing.F) {
	seed := func(payloads ...[]byte) {
		var stream []byte
		for i, payload := range payloads {
			marker := payload[0]&0x1f != typeFUA || payload[1]&0x40 != 0
			p := rtp(marker, payloadType, uint16(i), 0, 1, payload)
			stream = append(binary.BigEndian.AppendUint16(stream, uint16(len(p))), p...)
		}
		f.Add(stream)
	}
	seed(idr, delta)
	seed(stapA(sps2, pps2, idr), delta)
	seed(stapA(aud, idr, idrTail))
	seed(idr, pps2, delta, idr)
	seed(stapA(spsID(3), ppsID(3, 3), slice(0x65, 0, 7, 3)), slice(0x41, 0, 5, 3))
	seed(append(stapA(sps2, pps2), 0, 9), idr, idr)
	seed(fuA(idr, 3)...)
	seed([]byte{0x78, 0xff, 0xff}, []byte{0x5c, 0x81})
	f.Add([]byte{0, 12, 0xbf, 0xe0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, stream []byte) {
		d, err := New(payloadType, [][]byte{sps1, pps1})
		if err != nil {
			t.Fatal(err)
		}
		haveKey := false
		for len(stream) >= 2 {
			n := min(int(binary.BigEndian.Uint16(stream)), len(stream)-2)
			unit, ok := d.Push(stream[2 : 2+n])
			stream = stream[2+n:]
			if cap(d.buf) != MaxUnitBytes || cap(d.nals) != maxNALs {
				t.Fatal("buffers grew")
			}
			if !ok {
				continue
			}
			if len(unit.Data) > MaxUnitBytes || !bytes.HasPrefix(unit.Data, []byte(startCode)) {
				t.Fatalf("bad unit %x", unit.Data)
			}
			var types []byte
			for _, nal := range bytes.Split(unit.Data, []byte(startCode))[1:] {
				types = append(types, nal[0]&0x1f)
			}
			// A key unit has its parameter sets before its first IDR slice; a delta unit needs an earlier key unit.
			sps, pps := bytes.IndexByte(types, typeSPS), bytes.IndexByte(types, typePPS)
			picture := bytes.IndexByte(types, typeIDR)
			if unit.Key && (sps < 0 || pps < sps || picture < pps) || !unit.Key && (picture >= 0 || !haveKey) {
				t.Fatalf("key=%v after key=%v with NAL types %v", unit.Key, haveKey, types)
			}
			haveKey = haveKey || unit.Key
		}
	})
}
