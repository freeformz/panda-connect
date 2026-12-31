package x1cdispatch

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const (
	journalMagic         = "x1c-journal-v1\x00"
	journalHeaderSize    = len(journalMagic) + 4 + 1 + sha256.Size + sha256.Size
	journalRecordSize    = sha256.Size + sha256.Size
	journalMaxFinished   = 4096
	journalMaxStateBytes = journalHeaderSize + journalMaxFinished*journalRecordSize
	journalMaxIdentifier = 4096
)

var (
	// ErrInvalidInput means an argument does not meet the journal contract.
	ErrInvalidInput = errors.New("x1cdispatch journal: invalid input")
	// ErrReservationPending means this device already has an active reservation.
	ErrReservationPending = errors.New("x1cdispatch journal: reservation pending")
	// ErrTokenFinished means this token was already confirmed for this device.
	ErrTokenFinished = errors.New("x1cdispatch journal: token already finished")
	// ErrTokenMismatch means confirmation did not identify the active reservation.
	ErrTokenMismatch = errors.New("x1cdispatch journal: token does not match active reservation")
	// ErrCorrupt means state is malformed or cannot be safely interpreted.
	ErrCorrupt = errors.New("x1cdispatch journal: corrupt state")
	// ErrJournalFull means operator recovery is required before more history can be recorded.
	ErrJournalFull = errors.New("x1cdispatch journal: finished-token history is full")
)

// Journal is a durable, fail-closed reservation journal rooted in the supplied data directory.
//
// The directory is expected to be the existing writable directory granted to the module. Every
// state filename is a SHA-256 hash, and state stores only hashes of identifiers. An active state is
// intentionally never expired or cleaned up: a crash or an uncertain external result requires an
// explicit operator decision and recovery, rather than an automatic retry that could duplicate a
// print. History is bounded; when full, stop and recover deliberately instead of deleting evidence.
type Journal struct {
	dir string
}

// NewJournal opens an existing module data directory. It does not create or modify state.
func NewJournal(dir string) (*Journal, error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: empty directory", ErrInvalidInput)
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: directory path: %v", ErrInvalidInput, err)
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return nil, fmt.Errorf("journal directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%w: journal directory is not a real directory", ErrInvalidInput)
	}
	return &Journal{dir: absolute}, nil
}

// Pending reports whether device has an active reservation. Malformed state is an error, never an
// invitation to retry.
func (j *Journal) Pending(device string) (bool, error) {
	deviceKey, err := validateDevice(device)
	if err != nil {
		return false, err
	}
	var pending bool
	err = j.withLock(func() error {
		state, exists, err := j.readState(deviceKey)
		if err != nil {
			return err
		}
		pending = exists && state.active
		return nil
	})
	return pending, err
}

// Reserve durably records one active reservation for device. It refuses every second reservation
// until Confirm has successfully recorded the first one as finished.
func (j *Journal) Reserve(device, token, digest string) error {
	deviceKey, err := validateDevice(device)
	if err != nil {
		return err
	}
	tokenHash, err := validateAndHash(token, 32, "token")
	if err != nil {
		return err
	}
	digestHash, err := validateAndHash(digest, 64, "digest")
	if err != nil {
		return err
	}
	return j.withLock(func() error {
		state, exists, err := j.readState(deviceKey)
		if err != nil {
			return err
		}
		if !exists {
			state = journalState{}
		}
		if state.active {
			return ErrReservationPending
		}
		if state.finished(tokenHash) {
			return ErrTokenFinished
		}
		if len(state.finishedTokens) >= journalMaxFinished {
			return ErrJournalFull
		}
		state.active = true
		state.activeToken = tokenHash
		state.activeDigest = digestHash
		return j.writeState(deviceKey, state)
	})
}

// Confirm records the definitive successful result for the active token. The job ID is hashed and
// retained only as confirmation evidence; no raw identifier is written to disk.
func (j *Journal) Confirm(device, token, jobID string) error {
	deviceKey, err := validateDevice(device)
	if err != nil {
		return err
	}
	tokenHash, err := validateAndHash(token, 32, "token")
	if err != nil {
		return err
	}
	jobHash, err := hashJobID(jobID)
	if err != nil {
		return err
	}
	return j.withLock(func() error {
		state, exists, err := j.readState(deviceKey)
		if err != nil {
			return err
		}
		if !exists || !state.active {
			return ErrTokenMismatch
		}
		if !equalHash(state.activeToken, tokenHash) {
			return ErrTokenMismatch
		}
		if state.finished(tokenHash) || len(state.finishedTokens) >= journalMaxFinished {
			return ErrCorrupt
		}
		state.finishedTokens = append(state.finishedTokens, journalRecord{token: tokenHash, job: jobHash})
		state.active = false
		state.activeToken = [sha256.Size]byte{}
		state.activeDigest = [sha256.Size]byte{}
		return j.writeState(deviceKey, state)
	})
}

type journalRecord struct {
	token [sha256.Size]byte
	job   [sha256.Size]byte
}

type journalState struct {
	active         bool
	activeToken    [sha256.Size]byte
	activeDigest   [sha256.Size]byte
	finishedTokens []journalRecord
}

func (s journalState) finished(token [sha256.Size]byte) bool {
	for _, record := range s.finishedTokens {
		if equalHash(record.token, token) {
			return true
		}
	}
	return false
}

func validateDevice(device string) ([sha256.Size]byte, error) {
	if device == "" || len(device) > journalMaxIdentifier || hasNUL(device) {
		return [sha256.Size]byte{}, fmt.Errorf("%w: device", ErrInvalidInput)
	}
	return hashIdentifier("device", device), nil
}

func validateAndHash(value string, length int, name string) ([sha256.Size]byte, error) {
	if len(value) != length {
		return [sha256.Size]byte{}, fmt.Errorf("%w: %s", ErrInvalidInput, name)
	}
	for i := 0; i < len(value); i++ {
		if !((value[i] >= '0' && value[i] <= '9') || (value[i] >= 'a' && value[i] <= 'f')) {
			return [sha256.Size]byte{}, fmt.Errorf("%w: %s", ErrInvalidInput, name)
		}
	}
	return hashIdentifier(name, value), nil
}

func hashJobID(jobID string) ([sha256.Size]byte, error) {
	if jobID == "" || len(jobID) > journalMaxIdentifier || hasNUL(jobID) {
		return [sha256.Size]byte{}, fmt.Errorf("%w: job ID", ErrInvalidInput)
	}
	return hashIdentifier("job", jobID), nil
}

func hashIdentifier(kind, value string) [sha256.Size]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(value))
	var result [sha256.Size]byte
	copy(result[:], h.Sum(nil))
	return result
}

func hasNUL(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] == 0 {
			return true
		}
	}
	return false
}

func equalHash(a, b [sha256.Size]byte) bool {
	var different byte
	for i := range a {
		different |= a[i] ^ b[i]
	}
	return different == 0
}

func (j *Journal) statePath(device [sha256.Size]byte) string {
	return filepath.Join(j.dir, fmt.Sprintf("%x", device))
}

func (j *Journal) readState(device [sha256.Size]byte) (journalState, bool, error) {
	path := j.statePath(device)
	data, exists, err := readRegular(path, journalMaxStateBytes)
	if err != nil {
		return journalState{}, false, err
	}
	if !exists {
		return journalState{}, false, nil
	}
	state, err := decodeState(data)
	if err != nil {
		return journalState{}, true, err
	}
	return state, true, nil
}

func encodeState(state journalState) ([]byte, error) {
	if len(state.finishedTokens) > journalMaxFinished {
		return nil, ErrJournalFull
	}
	if !state.active && (state.activeToken != [sha256.Size]byte{} || state.activeDigest != [sha256.Size]byte{}) {
		return nil, ErrCorrupt
	}
	if state.active && (state.activeToken == [sha256.Size]byte{} || state.activeDigest == [sha256.Size]byte{}) {
		return nil, ErrCorrupt
	}
	for _, record := range state.finishedTokens {
		if record.token == [sha256.Size]byte{} || record.job == [sha256.Size]byte{} {
			return nil, ErrCorrupt
		}
	}
	data := make([]byte, journalHeaderSize+len(state.finishedTokens)*journalRecordSize)
	copy(data, journalMagic)
	offset := len(journalMagic)
	binary.BigEndian.PutUint32(data[offset:offset+4], uint32(len(state.finishedTokens)))
	offset += 4
	if state.active {
		data[offset] = 1
	}
	offset++
	copy(data[offset:offset+sha256.Size], state.activeToken[:])
	offset += sha256.Size
	copy(data[offset:offset+sha256.Size], state.activeDigest[:])
	offset += sha256.Size
	for _, record := range state.finishedTokens {
		copy(data[offset:offset+sha256.Size], record.token[:])
		offset += sha256.Size
		copy(data[offset:offset+sha256.Size], record.job[:])
		offset += sha256.Size
	}
	return data, nil
}

func decodeState(data []byte) (journalState, error) {
	if len(data) < journalHeaderSize || len(data) > journalMaxStateBytes {
		return journalState{}, ErrCorrupt
	}
	if string(data[:len(journalMagic)]) != journalMagic {
		return journalState{}, ErrCorrupt
	}
	offset := len(journalMagic)
	count := int(binary.BigEndian.Uint32(data[offset : offset+4]))
	offset += 4
	if count > journalMaxFinished {
		return journalState{}, ErrCorrupt
	}
	activeByte := data[offset]
	offset++
	if activeByte > 1 {
		return journalState{}, ErrCorrupt
	}
	wantSize := journalHeaderSize + count*journalRecordSize
	if len(data) != wantSize {
		return journalState{}, ErrCorrupt
	}
	var state journalState
	state.active = activeByte == 1
	copy(state.activeToken[:], data[offset:offset+sha256.Size])
	offset += sha256.Size
	copy(state.activeDigest[:], data[offset:offset+sha256.Size])
	offset += sha256.Size
	if state.active {
		if state.activeToken == [sha256.Size]byte{} || state.activeDigest == [sha256.Size]byte{} {
			return journalState{}, ErrCorrupt
		}
	} else if state.activeToken != [sha256.Size]byte{} || state.activeDigest != [sha256.Size]byte{} {
		return journalState{}, ErrCorrupt
	}
	state.finishedTokens = make([]journalRecord, count)
	for i := range state.finishedTokens {
		copy(state.finishedTokens[i].token[:], data[offset:offset+sha256.Size])
		offset += sha256.Size
		copy(state.finishedTokens[i].job[:], data[offset:offset+sha256.Size])
		offset += sha256.Size
		if state.finishedTokens[i].token == [sha256.Size]byte{} || state.finishedTokens[i].job == [sha256.Size]byte{} {
			return journalState{}, ErrCorrupt
		}
		for prior := 0; prior < i; prior++ {
			if equalHash(state.finishedTokens[prior].token, state.finishedTokens[i].token) {
				return journalState{}, ErrCorrupt
			}
		}
		if state.active && equalHash(state.activeToken, state.finishedTokens[i].token) {
			return journalState{}, ErrCorrupt
		}
	}
	return state, nil
}

func (j *Journal) writeState(device [sha256.Size]byte, state journalState) error {
	data, err := encodeState(state)
	if err != nil {
		return err
	}
	return writeAtomic(j.statePath(device), data)
}

func (j *Journal) withLock(operation func() error) error {
	lockPath := filepath.Join(j.dir, fmt.Sprintf("%x", hashIdentifier("lock", "x1cdispatch")))
	fd, err := syscall.Open(lockPath, syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return fmt.Errorf("journal lock: %w", err)
	}
	lockFile := os.NewFile(uintptr(fd), lockPath)
	if lockFile == nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("journal lock: %w", ErrCorrupt)
	}
	defer lockFile.Close()
	info, err := lockFile.Stat()
	if err != nil || !info.Mode().IsRegular() {
		if err != nil {
			return fmt.Errorf("journal lock: %w", err)
		}
		return fmt.Errorf("journal lock: %w", ErrCorrupt)
	}
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("journal lock: %w", err)
	}
	defer func() { _ = syscall.Flock(fd, syscall.LOCK_UN) }()
	return operation()
}

func readRegular(path string, limit int) ([]byte, bool, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, true, fmt.Errorf("%w: symlink state", ErrCorrupt)
		}
		return nil, true, fmt.Errorf("journal state: %w", err)
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, true, fmt.Errorf("%w: state handle", ErrCorrupt)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, true, fmt.Errorf("journal state: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, true, fmt.Errorf("%w: state is not regular", ErrCorrupt)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, true, fmt.Errorf("journal state: %w", err)
	}
	if len(data) > limit {
		return nil, true, fmt.Errorf("%w: state is too large", ErrCorrupt)
	}
	return data, true, nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	var tempPath string
	var file *os.File
	for attempt := 0; attempt < 16; attempt++ {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return fmt.Errorf("journal temporary file: %w", err)
		}
		tempPath = filepath.Join(dir, fmt.Sprintf("%x", random))
		candidate, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_CLOEXEC, 0600)
		if err == nil {
			file = candidate
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("journal temporary file: %w", err)
		}
	}
	if file == nil {
		return fmt.Errorf("journal temporary file: %w", ErrCorrupt)
	}
	removeTemp := true
	defer func() {
		_ = file.Close()
		if removeTemp {
			_ = os.Remove(tempPath)
		}
	}()
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("journal state write: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("journal state sync: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("journal state close: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("journal state replace: %w", err)
	}
	removeTemp = false
	if err := syncDirectory(dir); err != nil {
		return fmt.Errorf("journal directory sync: %w", err)
	}
	return nil
}

func syncDirectory(path string) error {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.Close(fd)
		return ErrCorrupt
	}
	defer file.Close()
	return file.Sync()
}
