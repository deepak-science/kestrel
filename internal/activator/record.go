package activator

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	recordFile = "record.json"
	// recordLock serialises swaps; the record itself is replaced by rename,
	// so it can't carry the lock.
	recordLock = "record.lock"
	// maxRecordSize bounds the content of one swap; a record is a few hundred bytes.
	maxRecordSize = 1 << 20
	hashPrefix    = "sha256:"
)

// ExitLostRace is the exit code of a `record` whose expected hash no longer
// matches the file.
const ExitLostRace = 3

// RecordRequest is what `kest-activate record` reads on stdin. Expected is
// the hash of the file as the caller read it, or empty for no file; Content
// is the new file's bytes.
type RecordRequest struct {
	Expected string `json:"expected"`
	Content  []byte `json:"content"`
}

// RecordResult is what `kest-activate record` prints. Hash is the file's
// hash after the call: the new content's when Swapped, otherwise what is
// there now, or empty when there is no file.
type RecordResult struct {
	Swapped bool   `json:"swapped"`
	Hash    string `json:"hash"`
}

// RecordRead is what `kest-activate record --read` prints: the file's bytes
// and their hash, or an empty hash and no content when there is no file.
type RecordRead struct {
	Content []byte `json:"content"`
	Hash    string `json:"hash"`
}

// errMalformedRequest marks a request the caller got wrong, not a host failure.
var errMalformedRequest = errors.New("malformed record request")

// errAfterRename is a failure to sync the directory once the new file is in
// place: readers see the new content, though a crash could still lose it.
var errAfterRename = errors.New("syncing the state directory after the rename")

// HashRecord is the hash `record` compares and prints for content.
func HashRecord(content []byte) string {
	sum := sha256.Sum256(content)
	return hashPrefix + hex.EncodeToString(sum[:])
}

func readRecordRequest(r io.Reader) (RecordRequest, error) {
	var req RecordRequest
	// base64 in JSON is 4/3 of the content, plus the other field.
	data, err := io.ReadAll(io.LimitReader(r, 2*maxRecordSize))
	if err != nil {
		return req, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, fmt.Errorf("%w: %v", errMalformedRequest, err)
	}
	if dec.More() {
		return req, fmt.Errorf("%w: trailing data", errMalformedRequest)
	}
	if req.Content == nil {
		return req, fmt.Errorf("%w: no content", errMalformedRequest)
	}
	if len(req.Content) > maxRecordSize {
		return req, fmt.Errorf("%w: content over %d bytes", errMalformedRequest, maxRecordSize)
	}
	if req.Expected != "" {
		// Lowercase only: the compare is of strings, so an uppercase hash
		// would never match and read as a lost race.
		hexSum, ok := strings.CutPrefix(req.Expected, hashPrefix)
		if _, err := hex.DecodeString(hexSum); !ok || err != nil || len(hexSum) != 2*sha256.Size || hexSum != strings.ToLower(hexSum) {
			return req, fmt.Errorf("%w: expected %q is not %s<hex>", errMalformedRequest, req.Expected, hashPrefix)
		}
	}
	return req, nil
}

// SwapRecord replaces the deploy record with req.Content if the file's hash
// is still req.Expected. It knows nothing of the record's format.
func (h Host) SwapRecord(req RecordRequest) (RecordResult, error) {
	unlock, err := h.lockRecord()
	if err != nil {
		return RecordResult{}, err
	}
	defer unlock()

	path := filepath.Join(h.StateDir, recordFile)
	current := ""
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		current = HashRecord(data)
	case !errors.Is(err, fs.ErrNotExist):
		return RecordResult{}, fmt.Errorf("reading %s: %w", recordFile, err)
	}
	if current != req.Expected {
		return RecordResult{Hash: current}, nil
	}
	swapped := RecordResult{Swapped: true, Hash: HashRecord(req.Content)}
	if err := writeAtomic(h.StateDir, recordFile, req.Content, 0o600); err != nil {
		if errors.Is(err, errAfterRename) {
			return swapped, err
		}
		return RecordResult{}, err
	}
	return swapped, nil
}

// ReadRecord returns the deploy record for a caller that can't read the
// 0600 file itself. A rename replaces the file whole, so this needs no lock.
func (h Host) ReadRecord() (RecordRead, error) {
	data, err := os.ReadFile(filepath.Join(h.StateDir, recordFile))
	switch {
	case err == nil:
		return RecordRead{Content: data, Hash: HashRecord(data)}, nil
	case errors.Is(err, fs.ErrNotExist):
		return RecordRead{Content: []byte{}}, nil
	default:
		return RecordRead{}, fmt.Errorf("reading %s: %w", recordFile, err)
	}
}

func (h Host) lockRecord() (func(), error) {
	f, err := os.OpenFile(filepath.Join(h.StateDir, recordLock), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("locking %s: %w", recordFile, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("locking %s: %w", recordFile, err)
	}
	return func() { _ = f.Close() }, nil
}

// writeAtomic replaces dir/name with data, at mode perm, through a synced
// temp file and a rename, so a reader sees the old file or the new one,
// never a partial one.
func writeAtomic(dir, name string, data []byte, perm os.FileMode) error {
	fail := func(err error) error { return fmt.Errorf("writing %s: %w", name, err) }
	tmp, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fail(err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return fail(err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return fail(fmt.Errorf("%w: %v", errAfterRename, err))
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fail(fmt.Errorf("%w: %v", errAfterRename, err))
	}
	return nil
}
