package ftps

import (
	"errors"
	"slices"
	"testing"
)

func TestParseUnixListing(t *testing.T) {
	entries, err := ParseUnixListing([]byte("total 4\r\n"+
		"drwxr-xr-x 2 ftp ftp 0 Jan 05  2025 .\r\n"+
		"drwxr-xr-x 2 ftp ftp 0 Jan 05  2025 ..\r\n"+
		"drwxr-xr-x   2 ftp   ftp      4096 Jan  5 12:30 cache\r\n"+
		"-rw-r--r--+ 1 ftp ftp 12 Jan 05 2025 two  words \r\n"+
		"lrwxrwxrwx 1 ftp ftp 3 Jan 05 2025 link -> /private\r\n\r\n"), 3)
	want := []UnixEntry{
		{Name: "cache", Mode: "drwxr-xr-x", Size: 4096, Month: "Jan", Day: "5", YearOrClock: "12:30"},
		{Name: "two  words ", Mode: "-rw-r--r--+", Size: 12, Month: "Jan", Day: "05", YearOrClock: "2025"},
		{Name: "link", Mode: "lrwxrwxrwx", Size: 3, Month: "Jan", Day: "05", YearOrClock: "2025"},
	}
	if err != nil || !slices.Equal(entries, want) {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	if !entries[0].Folder() || entries[0].Special() || entries[1].Folder() || entries[1].Special() || !entries[2].Special() {
		t.Fatalf("entry types: %+v", entries)
	}
}

func TestParseUnixListingRejects(t *testing.T) {
	const prefix = "-rw-r--r-- 1 ftp ftp 1 Jan 05 2025"
	for name, line := range map[string]string{
		"leading space in name":  prefix + "  name",
		"leading tab in name":    prefix + " \tname",
		"tab separator":          prefix + "\tname",
		"leading unicode space":  prefix + " \u00a0name",
		"no name":                prefix + " ",
		"short record":           prefix,
		"leading space in line":  " " + prefix + " name",
		"other separators":       "-rw-r--r--\v1\vftp\vftp\v1\vJan\v05\v2025\vname",
		"unknown type":           "?rw-r--r-- 1 ftp ftp 1 Jan 05 2025 name",
		"bad permissions":        "-rw-r--r-z 1 ftp ftp 1 Jan 05 2025 name",
		"negative size":          "-rw-r--r-- 1 ftp ftp -1 Jan 05 2025 name",
		"not a listing":          "hello",
		"total without a number": "total garbage",
		"total negative":         "total -1",
		"total with suffix":      "total 4.0K",
		"total alone":            "total",
		"total indented":         " total 4",
		"DOS style":              "01-05-25  12:30PM  <DIR>  name",
		"valid then not a match": prefix + " name\r\ngarbage",
	} {
		if entries, err := ParseUnixListing([]byte(line+"\r\n"), 10); !errors.Is(err, ErrUnixListingFormat) || entries != nil {
			t.Errorf("%s: %+v, %v", name, entries, err)
		}
	}
	two := []byte(prefix + " a\r\n" + prefix + " b\r\n")
	if entries, err := ParseUnixListing(two, 1); !errors.Is(err, ErrUnixListingLimit) || entries != nil {
		t.Errorf("limit: %+v, %v", entries, err)
	}
}

func TestLookupUnixEntry(t *testing.T) {
	entries := []UnixEntry{{Name: "Twin"}, {Name: "twin"}, {Name: "one"}}
	for name, want := range map[string]int{"twin": 2, "Twin": 2, "one": 1, "One": 0, "TWIN": 0, "none": 0} {
		found, matches := LookupUnixEntry(entries, name)
		if matches != want || (want > 0) != (found.Name == name) {
			t.Errorf("%s: %+v, %d matches", name, found, matches)
		}
	}
}

func TestValidX1CSegment(t *testing.T) {
	for _, name := range []string{"cache", "a b.gcode.3mf", "-a", "(1).3mf"} {
		if !ValidX1CSegment(name) {
			t.Errorf("rejected %q", name)
		}
	}
	for _, name := range []string{"", ".", "..", "a[1]", "a]", "{a,b}", "a}", "*", "a?", "a/b", " a", "a ", "a\tb"} {
		if ValidX1CSegment(name) {
			t.Errorf("accepted %q", name)
		}
	}
}
