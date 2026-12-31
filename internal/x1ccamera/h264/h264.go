// Package h264 reassembles H.264 access units from RTP packets into Annex B byte streams suitable for a WebCodecs
// VideoDecoder. It neither decodes nor transcodes video.
//
// It supports the subset of RFC 6184 non-interleaved mode needed for the X1 Carbon camera, not the whole RFC. In
// particular it relies on the RTP marker bit to end every access unit: a unit without one is dropped, never inferred
// from the next timestamp.
//
// Packets must arrive in sequence order, as they do when interleaved on an RTSP TCP connection: nothing is reordered,
// and any gap is treated as loss. An access unit that lost a packet, or had an invalid one, is dropped whole. Delta
// units are then dropped until the next intact IDR picture, and parameter sets that only the stream announced have to
// be sent again, as what was lost may have changed them. They are also dropped after parameter sets change, until an
// IDR picture delivers the new ones.
//
// A picture must start with the slice that holds its first macroblock, which is how a missing start is detected, so
// streams using arbitrary slice order are not supported. Neither are data partitioning, scalable or multiview
// extensions, or recovery by intra refresh without IDR pictures.
package h264

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"slices"
)

// MaxUnitBytes is the largest access unit, including start codes and parameter sets, that a Decoder returns.
const MaxUnitBytes = 512 << 10

const (
	maxNALs     = 256
	maxSets     = 8 // Distinct IDs per parameter set type.
	maxSetBytes = 4 << 10

	// The largest IDs that H.264 allows.
	maxSPSID = 31
	maxPPSID = 255

	headerBytes = 12 // The fixed RTP header.
)

// NAL unit types from H.264 table 7-1, and the RTP payload structures from RFC 6184.
const (
	typeSlice     = 1
	typeIDR       = 5
	typeSEI       = 6
	typeSPS       = 7
	typePPS       = 8
	typeAUD       = 9
	typeEndSeq    = 10
	typeEndStream = 11
	typeFiller    = 12
	typeSTAPA     = 24
	typeFUA       = 28
)

const startCode = "\x00\x00\x00\x01"

// emulated reports whether a NAL unit holds a start code, which H.264 forbids and which would split it in Annex B.
func emulated(nal []byte) bool {
	return bytes.Contains(nal, []byte(startCode[1:]))
}

// Unit is one complete access unit.
type Unit struct {
	// Data is the access unit in Annex B form. It belongs to the receiver; the Decoder never touches it again.
	Data []byte
	// Timestamp is the RTP timestamp in 90 kHz ticks, with its arbitrary origin and 32-bit wraparound.
	Timestamp uint32
	// Key reports an IDR picture. Its Data includes SPS and PPS, so decoding can start there.
	Key bool
}

// paramSet is a sequence or picture parameter set.
type paramSet struct {
	id  uint32
	sps uint32 // In a PPS, the ID of the SPS it refers to.
	nal []byte // In Annex B form, never modified.
}

// paramSets holds the latest parameter set of each ID. Its slices are replaced, never modified, so copies of a
// paramSets are independent.
type paramSets struct {
	sps, pps []paramSet
}

// add stores a parameter set NAL unit, without start code, in place of any set of its type with the same ID. changed
// is false if it only repeats a stored set. ok is false if the set is invalid or there is no room for another ID.
func (s *paramSets) add(nal []byte) (changed, ok bool) {
	if len(nal) < 2 || len(nal) > maxSetBytes || emulated(nal) {
		return false, false
	}
	var set paramSet
	list, r := &s.sps, readPayload(nal)
	// The mask keeps the forbidden bit, so a set with it on matches no case.
	switch nal[0] & 0x9f {
	case typeSPS:
		r.skip(24) // profile_idc, the constraint flags and level_idc.
		set.id = r.ue(maxSPSID)
	case typePPS:
		list = &s.pps
		set.id = r.ue(maxPPSID)
		set.sps = r.ue(maxSPSID)
	default:
		return false, false
	}
	if r.bad {
		return false, false
	}
	i := find(*list, set.id)
	if i >= 0 && bytes.Equal((*list)[i].nal[len(startCode):], nal) {
		return false, true
	}
	if i < 0 && len(*list) == maxSets {
		return false, false
	}
	set.nal = append([]byte(startCode), nal...)
	if i < 0 {
		*list = append(slices.Clip(*list), set)
	} else {
		*list = slices.Clone(*list)
		(*list)[i] = set
	}
	return true, true
}

// resolves reports whether the PPS with the given ID and the SPS it refers to are both stored.
func (s paramSets) resolves(pps uint32) bool {
	i := find(s.pps, pps)
	return i >= 0 && find(s.sps, s.pps[i].sps) >= 0
}

// annexB returns every SPS, then every PPS whose SPS is stored.
func (s paramSets) annexB() []byte {
	var b []byte
	for _, set := range s.sps {
		b = append(b, set.nal...)
	}
	for _, set := range s.pps {
		if find(s.sps, set.sps) >= 0 {
			b = append(b, set.nal...)
		}
	}
	return b
}

func find(list []paramSet, id uint32) int {
	return slices.IndexFunc(list, func(set paramSet) bool { return set.id == id })
}

// confirmed returns the sets of list that initial holds unchanged.
func confirmed(list, initial []paramSet) []paramSet {
	return slices.DeleteFunc(slices.Clone(list), func(set paramSet) bool {
		return !slices.ContainsFunc(initial, func(other paramSet) bool { return bytes.Equal(set.nal, other.nal) })
	})
}

// bitReader reads the first 64 bits of a NAL unit's payload. Reading more, or a value over its limit, sets bad.
type bitReader struct {
	next uint64 // The unread bits, left aligned.
	left int
	bad  bool
}

// readPayload reads what follows the header byte of nal, without its emulation prevention bytes.
func readPayload(nal []byte) bitReader {
	var r bitReader
	zeros := 0
	for _, b := range nal[1:] {
		if r.left == 64 {
			break
		}
		if zeros >= 2 && b == 3 {
			zeros = 0
			continue
		}
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
		r.next |= uint64(b) << (56 - r.left)
		r.left += 8
	}
	return r
}

func (r *bitReader) skip(n int) {
	if n > r.left {
		r.bad, n = true, r.left
	}
	r.next <<= n
	r.left -= n
}

// ue reads an unsigned Exp-Golomb value, ue(v) in H.264, of at most limit.
func (r *bitReader) ue(limit uint32) uint32 {
	length := 2*bits.LeadingZeros64(r.next) + 1
	if length > r.left {
		r.bad = true
		return 0
	}
	value := r.next>>(64-length) - 1
	r.skip(length)
	if value > uint64(limit) {
		r.bad = true
	}
	return uint32(value)
}

// Decoder depacketizes one RTP stream. It is not safe for concurrent use.
type Decoder struct {
	payloadType uint8

	// Parameter sets from New, and those with the latest seen in the stream.
	initial, sets paramSets

	// The last packet of this stream, valid once started.
	started   bool
	ssrc      uint32
	sequence  uint16
	timestamp uint32

	// The pending access unit in Annex B form and the offset of each of its start codes. Neither ever grows beyond
	// the capacity allocated by New.
	buf        []byte
	nals       []int
	fragmented bool // The last NAL unit is an unfinished FU-A.
	skip       bool // Part of the current access unit was lost or invalid, so the rest of it is ignored.

	synced bool // Every picture since an IDR, and every parameter set change, has been returned.
}

// New returns a Decoder for the negotiated dynamic RTP payload type. parameterSets holds the SPS and PPS NAL units,
// without start codes, from the SDP sprop-parameter-sets attribute; it may be empty if the stream carries them.
func New(payloadType uint8, parameterSets [][]byte) (*Decoder, error) {
	if payloadType < 96 || payloadType > 127 {
		return nil, errors.New("h264: payload type is not dynamic")
	}
	var sets paramSets
	for _, nal := range parameterSets {
		if _, ok := sets.add(nal); !ok {
			return nil, errors.New("h264: invalid or too many parameter sets")
		}
	}
	return &Decoder{
		payloadType: payloadType,
		initial:     sets,
		sets:        sets,
		buf:         make([]byte, 0, MaxUnitBytes),
		nals:        make([]int, 0, maxNALs),
	}, nil
}

// Push consumes one whole RTP packet, which it does not retain. It returns true when the packet's marker bit completes
// a usable access unit. Invalid packets are not reported: they are dropped along with the pictures that depend on them.
func (d *Decoder) Push(packet []byte) (Unit, bool) {
	if len(packet) < headerBytes || packet[0]>>6 != 2 {
		d.damage()
		return Unit{}, false
	}
	// Another payload type is not this stream, whatever follows its header. If it used up a sequence number, the gap is
	// noticed below.
	if packet[1]&0x7f != d.payloadType {
		return Unit{}, false
	}
	marker := packet[1]&0x80 != 0
	sequence := binary.BigEndian.Uint16(packet[2:])
	timestamp := binary.BigEndian.Uint32(packet[4:])
	ssrc := binary.BigEndian.Uint32(packet[8:])

	if timestamp != d.timestamp {
		if len(d.nals) > 0 { // The pending unit never got its marker.
			d.lose()
		}
		d.skip = false
	}
	// What is missing may be part of this unit, such as the parameter sets ahead of its picture.
	if d.started && (ssrc != d.ssrc || sequence != d.sequence+1) {
		d.damage()
		if ssrc != d.ssrc { // Nothing learned from the old source applies to a new one.
			d.sets = d.initial
		}
	}
	d.started, d.ssrc, d.sequence, d.timestamp = true, ssrc, sequence, timestamp

	if !d.skip {
		payload, ok := rtpPayload(packet)
		if !ok || !d.depacketize(payload) || marker && d.fragmented {
			d.damage()
		}
	}
	if !marker {
		return Unit{}, false
	}
	if d.skip {
		d.skip = false
		return Unit{}, false
	}
	unit, ok := d.finish()
	d.discard()
	return unit, ok
}

// rtpPayload validates the framing of an RTP packet (RFC 3550) whose fixed header has been checked, and returns its
// non-empty payload.
func rtpPayload(packet []byte) ([]byte, bool) {
	start, end := headerBytes+4*int(packet[0]&0x0f), len(packet)
	if packet[0]&0x10 != 0 { // Header extension.
		if end < start+4 {
			return nil, false
		}
		start += 4 + 4*int(binary.BigEndian.Uint16(packet[start+2:]))
	}
	if packet[0]&0x20 != 0 { // Padding, counted by the last byte, which is part of it.
		padding := int(packet[end-1])
		if padding == 0 {
			return nil, false
		}
		end -= padding
	}
	if start >= end {
		return nil, false
	}
	return packet[start:end], true
}

// discard drops the pending access unit.
func (d *Decoder) discard() {
	d.buf, d.nals, d.fragmented = d.buf[:0], d.nals[:0], false
}

// lose drops the pending access unit and waits for an IDR picture, because a picture may be missing. So may a change
// to the parameter sets, so only those that New was also given are kept.
func (d *Decoder) lose() {
	d.discard()
	d.synced = false
	d.sets = paramSets{confirmed(d.sets.sps, d.initial.sps), confirmed(d.sets.pps, d.initial.pps)}
}

// damage loses the pending access unit and ignores the rest of it.
func (d *Decoder) damage() {
	d.lose()
	d.skip = true
}

// reject loses the pending access unit and returns nothing.
func (d *Decoder) reject() (Unit, bool) {
	d.lose()
	return Unit{}, false
}

// depacketize adds a non-empty RTP payload to the pending access unit. It reports false if the payload is malformed or
// does not fit. The NAL units themselves are checked by finish.
func (d *Decoder) depacketize(payload []byte) bool {
	nalType := payload[0] & 0x1f
	if payload[0]&0x80 != 0 || d.fragmented && nalType != typeFUA {
		return false
	}
	switch nalType {
	case typeSTAPA:
		rest := payload[1:]
		if len(rest) == 0 {
			return false
		}
		for len(rest) > 0 {
			if len(rest) < 2 {
				return false
			}
			size := int(binary.BigEndian.Uint16(rest))
			rest = rest[2:]
			if size == 0 || size > len(rest) || !d.addNAL(rest[0], rest[1:size]) {
				return false
			}
			rest = rest[size:]
		}
		return true
	case typeFUA:
		return d.addFragment(payload)
	default:
		return d.addNAL(payload[0], payload[1:])
	}
}

func (d *Decoder) addNAL(header byte, body []byte) bool {
	if len(d.nals) == maxNALs || len(d.buf)+len(startCode)+1+len(body) > MaxUnitBytes {
		return false
	}
	d.nals = append(d.nals, len(d.buf))
	d.buf = append(append(append(d.buf, startCode...), header), body...)
	return true
}

func (d *Decoder) addFragment(payload []byte) bool {
	if len(payload) < 3 {
		return false
	}
	first, last := payload[1]&0x80 != 0, payload[1]&0x40 != 0
	header := payload[0]&0xe0 | payload[1]&0x1f // The header of the fragmented NAL unit.
	body := payload[2:]
	if first {
		if last || d.fragmented || !d.addNAL(header, body) {
			return false
		}
	} else {
		if !d.fragmented || d.nal(len(d.nals) - 1)[len(startCode)] != header || len(d.buf)+len(body) > MaxUnitBytes {
			return false
		}
		d.buf = append(d.buf, body...)
	}
	d.fragmented = !last
	return true
}

// nal returns the i'th pending NAL unit, including its start code.
func (d *Decoder) nal(i int) []byte {
	end := len(d.buf)
	if i+1 < len(d.nals) {
		end = d.nals[i+1]
	}
	return d.buf[d.nals[i]:end]
}

// finish checks the pending access unit, which has all its packets, and returns it if a decoder can use it.
func (d *Decoder) finish() (Unit, bool) {
	sets := d.sets // Updated with the parameter sets in this unit.
	var changed, picture, key bool
	var setBytes int                  // Taken up by parameter sets in this unit.
	var referenced [maxPPSID + 1]bool // The PPS IDs that slices refer to.
	for i := range d.nals {
		nal := d.nal(i)
		header := nal[len(startCode):]
		if emulated(header) {
			return d.reject()
		}
		// The mask keeps the forbidden bit, so a NAL unit with it on matches no case.
		switch header[0] & 0x9f {
		case typeSlice, typeIDR:
			idr := header[0]&0x1f == typeIDR
			r := readPayload(header)
			firstMB := r.ue(math.MaxUint32)
			r.ue(9) // slice_type
			pps := r.ue(maxPPSID)
			// A picture whose first slice does not start at macroblock 0 is missing its start.
			if r.bad || !picture && firstMB != 0 || picture && idr != key {
				return d.reject()
			}
			picture, key, referenced[pps] = true, idr, true
		case typeSPS, typePPS:
			updated, ok := sets.add(header)
			if !ok {
				return d.reject()
			}
			changed = changed || updated
			setBytes += len(nal)
		case typeSEI, typeAUD, typeEndSeq, typeEndStream, typeFiller:
		default:
			return d.reject()
		}
	}
	d.sets = sets
	// A decoder has not necessarily been given changed sets until a key unit delivers them all.
	if changed {
		d.synced = false
	}
	// A unit without a picture, such as parameter sets sent with their own marker, has nothing to decode.
	if !picture {
		return Unit{}, false
	}
	for pps, used := range referenced {
		if used && !d.sets.resolves(uint32(pps)) {
			d.synced = false
			return Unit{}, false
		}
	}
	if !key {
		if !d.synced {
			return Unit{}, false
		}
		return Unit{Data: bytes.Clone(d.buf), Timestamp: d.timestamp}, true
	}

	// A key unit is rebuilt with every current parameter set ahead of the picture, whether or not it carried them.
	ahead := d.sets.annexB()
	size := len(ahead) + len(d.buf) - setBytes
	if size > MaxUnitBytes {
		d.synced = false
		return Unit{}, false
	}
	data := make([]byte, 0, size)
	first := 0
	if d.nal(0)[len(startCode)]&0x1f == typeAUD { // An access unit delimiter stays in front.
		data = append(data, d.nal(0)...)
		first = 1
	}
	data = append(data, ahead...)
	for i := first; i < len(d.nals); i++ {
		nal := d.nal(i)
		if nalType := nal[len(startCode)] & 0x1f; nalType != typeSPS && nalType != typePPS {
			data = append(data, nal...)
		}
	}
	d.synced = true
	return Unit{Data: data, Timestamp: d.timestamp, Key: true}, true
}
