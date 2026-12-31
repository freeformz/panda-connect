package x1cdispatch

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	testDevice = "printer-serial-001"
	testToken  = "0123456789abcdef0123456789abcdef"
	testDigest = testToken + testToken
)

func newTestJournal(t *testing.T) *Journal {
	t.Helper()
	journal, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return journal
}

func TestJournalReserveConfirmPersistsAndRejectsReplay(t *testing.T) {
	journal := newTestJournal(t)
	pending, err := journal.Pending(testDevice)
	if err != nil || pending {
		t.Fatalf("initial Pending = %v, %v", pending, err)
	}
	if err := journal.Reserve(testDevice, testToken, testDigest); err != nil {
		t.Fatal(err)
	}
	if pending, err := journal.Pending(testDevice); err != nil || !pending {
		t.Fatalf("active Pending = %v, %v", pending, err)
	}
	if err := journal.Reserve(testDevice, testToken, testDigest); !errors.Is(err, ErrReservationPending) {
		t.Fatalf("duplicate active Reserve error = %v", err)
	}
	if err := journal.Confirm(testDevice, testToken, "job-001"); err != nil {
		t.Fatal(err)
	}
	if pending, err := journal.Pending(testDevice); err != nil || pending {
		t.Fatalf("confirmed Pending = %v, %v", pending, err)
	}
	if err := journal.Reserve(testDevice, testToken, testDigest); !errors.Is(err, ErrTokenFinished) {
		t.Fatalf("replayed Reserve error = %v", err)
	}
	if err := journal.Confirm(testDevice, testToken, "job-001"); !errors.Is(err, ErrTokenMismatch) {
		t.Fatalf("replayed Confirm error = %v", err)
	}

	other, err := NewJournal(journal.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Reserve(testDevice, nextTestToken(1), testDigest); err != nil {
		t.Fatal(err)
	}
	if pending, err := journal.Pending(testDevice); err != nil || !pending {
		t.Fatalf("second active Pending = %v, %v", pending, err)
	}
}

func TestJournalValidation(t *testing.T) {
	journal := newTestJournal(t)
	bad := []struct {
		name string
		op   func() error
	}{
		{"empty device", func() error { return journal.Reserve("", testToken, testDigest) }},
		{"empty token", func() error { return journal.Reserve(testDevice, "", testDigest) }},
		{"uppercase token", func() error { return journal.Reserve(testDevice, strings.ToUpper(testToken), testDigest) }},
		{"short digest", func() error { return journal.Reserve(testDevice, testToken, "abc") }},
		{"uppercase digest", func() error { return journal.Reserve(testDevice, testToken, strings.ToUpper(testDigest)) }},
		{"empty job", func() error { return journal.Confirm(testDevice, testToken, "") }},
		{"NUL device", func() error {
			_, err := journal.Pending("printer\x00serial")
			return err
		}},
	}
	for _, test := range bad {
		t.Run(test.name, func(t *testing.T) {
			if err := test.op(); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestJournalDoesNotStoreRawIdentifiers(t *testing.T) {
	journal := newTestJournal(t)
	device := "serial-NOT-ON-DISK"
	token := "abcdefabcdefabcdefabcdefabcdefab"
	digest := strings.Repeat("abcdef", 10) + "abcd"
	if err := journal.Reserve(device, token, digest); err != nil {
		t.Fatal(err)
	}
	if err := journal.Confirm(device, token, "job-NOT-ON-DISK"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(journal.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if len(entry.Name()) != 64 || strings.Trim(entry.Name(), "0123456789abcdef") != "" {
			t.Fatalf("unsafe journal filename %q", entry.Name())
		}
		data, err := os.ReadFile(filepath.Join(journal.dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range []string{device, token, digest, "job-NOT-ON-DISK"} {
			if strings.Contains(string(data), raw) {
				t.Fatalf("raw identifier %q found in %q", raw, entry.Name())
			}
		}
	}
}

func TestJournalMalformedAndSymlinkStateFailClosed(t *testing.T) {
	journal := newTestJournal(t)
	device := "malformed-device"
	deviceKey, err := validateDevice(device)
	if err != nil {
		t.Fatal(err)
	}
	statePath := journal.statePath(deviceKey)
	if err := os.WriteFile(statePath, []byte("not a journal"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Pending(device); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("malformed Pending error = %v", err)
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, statePath); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Pending(device); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("symlink Pending error = %v", err)
	}
}

func TestJournalSeparateHandlesSerialize(t *testing.T) {
	journal := newTestJournal(t)
	other, err := NewJournal(journal.dir)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 24
	var wait sync.WaitGroup
	var mu sync.Mutex
	var successes, pending int
	wait.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wait.Done()
			err := other.Reserve(testDevice, testToken, testDigest)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successes++
			case errors.Is(err, ErrReservationPending):
				pending++
			default:
				t.Errorf("concurrent Reserve error = %v", err)
			}
		}()
	}
	wait.Wait()
	if successes != 1 || pending != workers-1 {
		t.Fatalf("concurrent outcomes = successes %d, pending %d", successes, pending)
	}
}

func TestJournalConcurrentConfirmIsAtMostOnce(t *testing.T) {
	journal := newTestJournal(t)
	if err := journal.Reserve(testDevice, testToken, testDigest); err != nil {
		t.Fatal(err)
	}
	const workers = 24
	var wait sync.WaitGroup
	var mu sync.Mutex
	var successes, mismatches int
	wait.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wait.Done()
			err := journal.Confirm(testDevice, testToken, "job-001")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successes++
			case errors.Is(err, ErrTokenMismatch):
				mismatches++
			default:
				t.Errorf("concurrent Confirm error = %v", err)
			}
		}()
	}
	wait.Wait()
	if successes != 1 || mismatches != workers-1 {
		t.Fatalf("concurrent outcomes = successes %d, mismatches %d", successes, mismatches)
	}
}

func TestJournalNewRejectsSymlinkDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := NewJournal(link); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("symlink NewJournal error = %v", err)
	}
}

func TestJournalActiveStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	journal, err := NewJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Reserve(testDevice, testToken, testDigest); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if pending, err := restarted.Pending(testDevice); err != nil || !pending {
		t.Fatalf("restarted Pending = %v, %v", pending, err)
	}
	if err := restarted.Reserve(testDevice, nextTestToken(2), testDigest); !errors.Is(err, ErrReservationPending) {
		t.Fatalf("restarted second Reserve error = %v", err)
	}
}

func nextTestToken(n byte) string {
	return "0123456789abcdef0123456789abcde" + string("0123456789abcdef"[n:n+1])
}
