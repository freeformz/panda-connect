package ftps

// Rules shared by the X1C storage reader and the read-only storage probe.

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// X1COperationTimeout bounds one whole X1C storage operation, from dialing to the last reply.
const X1COperationTimeout = 10 * time.Second

// Bounds on one X1C directory listing. A longer one is refused, never cut short.
const (
	X1CMaxListingBytes   = 256 << 10
	X1CMaxListingEntries = 1000
)

// X1CGlobChars are the characters an FTP server may expand in a LIST argument beyond those ValidSegment rejects.
const X1CGlobChars = "[]{}"

// ValidX1CSegment is ValidSegment without X1CGlobChars. It applies to directory and file names alike.
func ValidX1CSegment(s string) bool { return ValidSegment(s) && !strings.ContainsAny(s, X1CGlobChars) }

// Errors returned by ParseUnixListing. They never quote the listing.
var (
	ErrUnixListingFormat = errors.New("FTPS listing is not a strict Unix LIST reply")
	ErrUnixListingLimit  = errors.New("FTPS listing has too many entries")
)

var (
	unixModePattern  = regexp.MustCompile(`^[-dlbcps][-rwxsStT]{9}[.+@]?$`)
	unixTotalPattern = regexp.MustCompile(`^total +[0-9]+$`) // the block count some servers print first
)

// UnixEntry is one record of a Unix LIST reply.
type UnixEntry struct {
	Name                    string // as listed, so it may fail ValidX1CSegment
	Mode                    string // type and permission characters
	Size                    int64
	Month, Day, YearOrClock string
}

// Folder reports whether the entry is a directory, not a link to one.
func (e UnixEntry) Folder() bool { return e.Mode[0] == 'd' }

// Special reports whether the entry is neither a directory nor a regular file.
func (e UnixEntry) Special() bool { return e.Mode[0] != 'd' && e.Mode[0] != '-' }

// ParseUnixListing reads at most maxEntries records, skipping "." and "..". Any line that is not a record fails the
// whole listing. Exactly one space separates the date from the name: further leading whitespace could be padding or
// part of the name, so it fails too. Callers bound the listing's bytes.
func ParseUnixListing(data []byte, maxEntries int) ([]UnixEntry, error) {
	var entries []UnixEntry
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || unixTotalPattern.MatchString(line) {
			continue
		}
		var fields [8]string
		rest := line
		for i := range fields {
			if i > 0 {
				rest = strings.TrimLeft(rest, " \t")
			}
			end := strings.IndexAny(rest, " \t")
			if end < 0 {
				return nil, ErrUnixListingFormat
			}
			fields[i], rest = rest[:end], rest[end:]
		}
		name, spaced := strings.CutPrefix(rest, " ")
		first, _ := utf8.DecodeRuneInString(name)
		if !spaced || name == "" || unicode.IsSpace(first) || !unixModePattern.MatchString(fields[0]) {
			return nil, ErrUnixListingFormat
		}
		size, err := strconv.ParseInt(fields[4], 10, 64)
		if err != nil || size < 0 {
			return nil, ErrUnixListingFormat
		}
		if fields[0][0] == 'l' {
			name, _, _ = strings.Cut(name, " -> ")
		}
		if name == "." || name == ".." {
			continue
		}
		if len(entries) >= maxEntries {
			return nil, ErrUnixListingLimit
		}
		entries = append(entries, UnixEntry{
			Name: name, Mode: fields[0], Size: size, Month: fields[5], Day: fields[6], YearOrClock: fields[7],
		})
	}
	return entries, nil
}

// LookupUnixEntry returns the entry spelled exactly name. matches counts every case-insensitive spelling, as the card's
// FAT filesystem does, and is zero when the exact one is not listed.
func LookupUnixEntry(entries []UnixEntry, name string) (found UnixEntry, matches int) {
	exact := false
	for _, e := range entries {
		if !strings.EqualFold(e.Name, name) {
			continue
		}
		matches++
		if e.Name == name {
			found, exact = e, true
		}
	}
	if !exact {
		return UnixEntry{}, 0
	}
	return found, matches
}
