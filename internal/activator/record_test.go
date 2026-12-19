package activator

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func recordHost(t *testing.T) Host {
	t.Helper()
	return Host{StateDir: t.TempDir()}
}

type recordCall struct {
	code           int
	result         RecordResult
	stdout, stderr string
}

func runRecord(t *testing.T, h Host, expected string, content []byte) recordCall {
	t.Helper()
	in, err := json.Marshal(RecordRequest{Expected: expected, Content: content})
	if err != nil {
		t.Fatal(err)
	}
	return runRecordRaw(t, h, string(in))
}

func runRecordRaw(t *testing.T, h Host, in string) recordCall {
	t.Helper()
	var stdout, stderr bytes.Buffer
	c := recordCall{code: h.run([]string{"record"}, strings.NewReader(in), &stdout, &stderr)}
	c.stdout, c.stderr = stdout.String(), stderr.String()
	if c.stdout != "" {
		if err := json.Unmarshal(stdout.Bytes(), &c.result); err != nil {
			t.Fatalf("stdout %q: %v", c.stdout, err)
		}
	}
	return c
}

func readRecord(t *testing.T, h Host) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.StateDir, recordFile))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRecordCreate(t *testing.T) {
	h := recordHost(t)
	content := []byte(`{"project":"demo"}`)
	c := runRecord(t, h, "", content)
	if c.code != 0 {
		t.Fatalf("exit %d, stderr %q", c.code, c.stderr)
	}
	want := RecordResult{Swapped: true, Hash: HashRecord(content)}
	if c.result != want {
		t.Errorf("result %+v, want %+v", c.result, want)
	}
	if got := readRecord(t, h); !bytes.Equal(got, content) {
		t.Errorf("record.json = %q, want %q", got, content)
	}
}

func TestRecordSwap(t *testing.T) {
	h := recordHost(t)
	old, next := []byte("old"), []byte("new")
	mustWrite(t, filepath.Join(h.StateDir, recordFile), string(old))
	c := runRecord(t, h, HashRecord(old), next)
	if c.code != 0 {
		t.Fatalf("exit %d, stderr %q", c.code, c.stderr)
	}
	if want := (RecordResult{Swapped: true, Hash: HashRecord(next)}); c.result != want {
		t.Errorf("result %+v, want %+v", c.result, want)
	}
	if got := readRecord(t, h); !bytes.Equal(got, next) {
		t.Errorf("record.json = %q, want %q", got, next)
	}
}

// The activator never parses the record, so any bytes round-trip.
func TestRecordFormatBlind(t *testing.T) {
	h := recordHost(t)
	content := []byte{0, 0xff, '\n', '{', 0x80}
	if c := runRecord(t, h, "", content); c.code != 0 {
		t.Fatalf("exit %d, stderr %q", c.code, c.stderr)
	}
	if got := readRecord(t, h); !bytes.Equal(got, content) {
		t.Errorf("record.json = %q, want %q", got, content)
	}
	if c := runRecord(t, h, HashRecord(content), []byte{}); c.code != 0 {
		t.Fatalf("swap to empty: exit %d, stderr %q", c.code, c.stderr)
	}
	if got := readRecord(t, h); len(got) != 0 {
		t.Errorf("record.json = %q, want empty", got)
	}
}

func TestRecordLostRace(t *testing.T) {
	existing := []byte("theirs")
	for _, tt := range []struct {
		name     string
		file     []byte // nil: no file
		expected string
		wantHash string
	}{
		{"file changed since read", existing, HashRecord([]byte("ours")), HashRecord(existing)},
		{"empty expected but a file exists", existing, "", HashRecord(existing)},
		{"file removed since read", nil, HashRecord([]byte("ours")), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := recordHost(t)
			if tt.file != nil {
				mustWrite(t, filepath.Join(h.StateDir, recordFile), string(tt.file))
			}
			c := runRecord(t, h, tt.expected, []byte("mine"))
			if c.code != ExitLostRace {
				t.Fatalf("exit %d, want %d; stderr %q", c.code, ExitLostRace, c.stderr)
			}
			if want := (RecordResult{Hash: tt.wantHash}); c.result != want {
				t.Errorf("result %+v, want %+v", c.result, want)
			}
			if !strings.Contains(c.stderr, "changed since it was read") {
				t.Errorf("stderr %q", c.stderr)
			}
			data, err := os.ReadFile(filepath.Join(h.StateDir, recordFile))
			if tt.file == nil {
				if !os.IsNotExist(err) {
					t.Errorf("record.json exists after a lost race on no file: %q, %v", data, err)
				}
			} else if !bytes.Equal(data, tt.file) {
				t.Errorf("record.json = %q, want it untouched", data)
			}
		})
	}
}

// Two writers read the same record; the second to swap loses and the first's
// write stands.
func TestRecordSecondWriterLoses(t *testing.T) {
	h := recordHost(t)
	base := []byte("base")
	mustWrite(t, filepath.Join(h.StateDir, recordFile), string(base))
	read := HashRecord(readRecord(t, h))

	if c := runRecord(t, h, read, []byte("first")); c.code != 0 {
		t.Fatalf("first writer: exit %d, stderr %q", c.code, c.stderr)
	}
	c := runRecord(t, h, read, []byte("second"))
	if c.code != ExitLostRace {
		t.Fatalf("second writer: exit %d, want %d", c.code, ExitLostRace)
	}
	if c.result.Hash != HashRecord([]byte("first")) {
		t.Errorf("hash %q, want the first writer's", c.result.Hash)
	}
	if got := string(readRecord(t, h)); got != "first" {
		t.Errorf("record.json = %q, want first", got)
	}
}

func TestRecordConcurrentSwaps(t *testing.T) {
	h := recordHost(t)
	const n = 16
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out, errOut bytes.Buffer
			in, _ := json.Marshal(RecordRequest{Content: []byte{byte('a' + i)}})
			codes[i] = h.run([]string{"record"}, bytes.NewReader(in), &out, &errOut)
		}()
	}
	wg.Wait()
	won := 0
	for i, code := range codes {
		switch code {
		case 0:
			won++
		case ExitLostRace:
		default:
			t.Errorf("writer %d: exit %d", i, code)
		}
	}
	if won != 1 {
		t.Errorf("%d writers swapped, want exactly 1", won)
	}
}

func TestRecordAtomicWrite(t *testing.T) {
	h := recordHost(t)
	path := filepath.Join(h.StateDir, recordFile)
	mustWrite(t, path, "old")
	// A rename leaves the old inode, and so this link, untouched; an
	// in-place write would change both.
	link := filepath.Join(h.StateDir, "old-link")
	if err := os.Link(path, link); err != nil {
		t.Fatal(err)
	}
	if c := runRecord(t, h, HashRecord([]byte("old")), []byte("new")); c.code != 0 {
		t.Fatalf("exit %d, stderr %q", c.code, c.stderr)
	}
	if got, _ := os.ReadFile(link); string(got) != "old" {
		t.Errorf("old inode = %q, want it untouched", got)
	}
	entries, err := os.ReadDir(h.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("temp file %s left behind", e.Name())
		}
	}
}

func TestRecordPermissions(t *testing.T) {
	h := recordHost(t)
	if c := runRecord(t, h, "", []byte("x")); c.code != 0 {
		t.Fatalf("exit %d, stderr %q", c.code, c.stderr)
	}
	for name, want := range map[string]os.FileMode{recordFile: 0o600, recordLock: 0o600} {
		fi, err := os.Stat(filepath.Join(h.StateDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode %o, want %o", name, got, want)
		}
	}
}

// A caller that can't write the state directory, as any user but root on a
// host, gets an error and leaves the record as it was.
func TestRecordUnwritableStateDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory")
	}
	h := recordHost(t)
	path := filepath.Join(h.StateDir, recordFile)
	mustWrite(t, path, "old")
	if err := os.Chmod(h.StateDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.StateDir, 0o755) })
	c := runRecord(t, h, HashRecord([]byte("old")), []byte("new"))
	if c.code != 1 || c.stdout != "" {
		t.Fatalf("exit %d, stdout %q; want 1 and no output", c.code, c.stdout)
	}
	if got, _ := os.ReadFile(path); string(got) != "old" {
		t.Errorf("record.json = %q, want it untouched", got)
	}
}

func TestRecordMalformedRequest(t *testing.T) {
	short := "sha256:" + strings.Repeat("a", 63)
	for name, in := range map[string]string{
		"empty stdin":       "",
		"not json":          "record",
		"no content":        `{"expected":""}`,
		"unknown field":     `{"content":"","hash":""}`,
		"content not b64":   `{"content":"!!"}`,
		"trailing data":     `{"content":""} {}`,
		"no hash prefix":    `{"expected":"` + strings.Repeat("a", 64) + `","content":""}`,
		"other algorithm":   `{"expected":"md5:` + strings.Repeat("a", 32) + `","content":""}`,
		"short hash":        `{"expected":"` + short + `","content":""}`,
		"non-hex hash":      `{"expected":"sha256:` + strings.Repeat("z", 64) + `","content":""}`,
		"uppercase hash":    `{"expected":"` + hashPrefix + strings.ToUpper(HashRecord([]byte("x"))[len(hashPrefix):]) + `","content":""}`,
		"content over 1MiB": `{"content":"` + strings.Repeat("A", (maxRecordSize/3+1)*4) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := recordHost(t)
			c := runRecordRaw(t, h, in)
			if c.code != 2 || c.stdout != "" {
				t.Errorf("exit %d, stdout %q; want 2 and no output (stderr %q)", c.code, c.stdout, c.stderr)
			}
			if _, err := os.Stat(filepath.Join(h.StateDir, recordFile)); !os.IsNotExist(err) {
				t.Errorf("record.json written: %v", err)
			}
		})
	}
}

// Once the new file is renamed into place, a failure to sync the directory
// still reports the swap, so a caller doesn't mistake its own write for a
// lost race.
func TestRecordFailureAfterRename(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens an unreadable directory")
	}
	h := recordHost(t)
	mustWrite(t, filepath.Join(h.StateDir, recordFile), "old")
	mustWrite(t, filepath.Join(h.StateDir, recordLock), "")
	// Write and search but no read: the temp file and rename work, opening
	// the directory to sync it doesn't.
	if err := os.Chmod(h.StateDir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.StateDir, 0o755) })
	c := runRecord(t, h, HashRecord([]byte("old")), []byte("new"))
	if c.code != 0 {
		t.Fatalf("exit %d, stderr %q", c.code, c.stderr)
	}
	if want := (RecordResult{Swapped: true, Hash: HashRecord([]byte("new"))}); c.result != want {
		t.Errorf("result %+v, want %+v", c.result, want)
	}
	if !strings.Contains(c.stderr, "warning: swapped") {
		t.Errorf("stderr %q, want a warning", c.stderr)
	}
	if got := string(readRecord(t, h)); got != "new" {
		t.Errorf("record.json = %q, want new", got)
	}
}

func runRecordRead(t *testing.T, h Host) (int, RecordRead, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := h.run([]string{"record", "--read"}, strings.NewReader(""), &stdout, &stderr)
	var res RecordRead
	if stdout.Len() > 0 {
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("stdout %q: %v", stdout.String(), err)
		}
	}
	return code, res, stderr.String()
}

func TestRecordRead(t *testing.T) {
	h := recordHost(t)
	content := []byte{0, 0xff, '\n', '{'}
	if c := runRecord(t, h, "", content); c.code != 0 {
		t.Fatalf("exit %d, stderr %q", c.code, c.stderr)
	}
	code, res, stderr := runRecordRead(t, h)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if !bytes.Equal(res.Content, content) || res.Hash != HashRecord(content) {
		t.Errorf("read %+v, want content %q and hash %s", res, content, HashRecord(content))
	}
	// The hash read is what a swap expects.
	if c := runRecord(t, h, res.Hash, []byte("next")); c.code != 0 {
		t.Fatalf("swap from read hash: exit %d, stderr %q", c.code, c.stderr)
	}
}

func TestRecordReadEmptyFile(t *testing.T) {
	h := recordHost(t)
	mustWrite(t, filepath.Join(h.StateDir, recordFile), "")
	code, res, stderr := runRecordRead(t, h)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if len(res.Content) != 0 || res.Hash != HashRecord(nil) {
		t.Errorf("read %+v, want empty content and the empty hash", res)
	}
}

func TestRecordReadMissing(t *testing.T) {
	h := recordHost(t)
	var stdout bytes.Buffer
	code := h.run([]string{"record", "--read"}, strings.NewReader(""), &stdout, &bytes.Buffer{})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got, want := strings.TrimSpace(stdout.String()), `{"content":"","hash":""}`; got != want {
		t.Errorf("stdout %s, want %s", got, want)
	}
}

func TestRecordReadUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	h := recordHost(t)
	path := filepath.Join(h.StateDir, recordFile)
	mustWrite(t, path, "x")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	code := h.run([]string{"record", "--read"}, strings.NewReader(""), &stdout, &bytes.Buffer{})
	if code != 1 || stdout.Len() != 0 {
		t.Errorf("exit %d, stdout %q; want 1 and no output", code, stdout.String())
	}
}

func TestRecordBadArgs(t *testing.T) {
	for _, args := range [][]string{{"record", "--write"}, {"record", "--read", "x"}, {"record", "read"}} {
		var stdout, stderr bytes.Buffer
		if code := (Host{StateDir: t.TempDir()}).run(args, strings.NewReader(""), &stdout, &stderr); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}
