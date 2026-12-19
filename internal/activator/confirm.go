package activator

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// The waiting switch listens on a root-only socket in the state directory,
// and only while it is awaiting a confirm. One request is one line, the
// resolved store path; one reply is one line, a confirmReply.
const confirmSocket = "confirm.sock"

// confirmIOTimeout bounds each read and write on a confirm connection.
const confirmIOTimeout = 10 * time.Second

type confirmReply struct {
	Record *SwitchRecord `json:"record,omitempty"`
	Error  string        `json:"error,omitempty"`
}

type confirmRequest struct {
	path string
	conn net.Conn
}

func (r confirmRequest) reply(rep confirmReply) {
	_ = r.conn.SetWriteDeadline(time.Now().Add(confirmIOTimeout))
	_ = json.NewEncoder(r.conn).Encode(rep)
	_ = r.conn.Close()
}

func (r confirmRequest) accept(rec SwitchRecord) { r.reply(confirmReply{Record: &rec}) }
func (r confirmRequest) reject(msg string)       { r.reply(confirmReply{Error: msg}) }

// confirmListener hands each request to the switch loop. Once closed, a
// request still queued is rejected, so a confirm racing the revert timer
// either wins or is told it lost.
type confirmListener struct {
	ln       net.Listener
	requests chan confirmRequest
	once     sync.Once
	wg       sync.WaitGroup
}

func (h Host) listen() (*confirmListener, error) {
	path := filepath.Join(h.StateDir, confirmSocket)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	l := &confirmListener{ln: ln, requests: make(chan confirmRequest)}
	l.wg.Add(1)
	go l.accept()
	return l, nil
}

func (l *confirmListener) accept() {
	defer l.wg.Done()
	for {
		conn, err := l.ln.Accept()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(confirmIOTimeout))
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			_ = conn.Close()
			continue
		}
		l.requests <- confirmRequest{path: line[:len(line)-1], conn: conn}
	}
}

// close stops listening and rejects any request not yet taken; it is safe
// to call more than once.
func (l *confirmListener) close() {
	l.once.Do(func() {
		_ = l.ln.Close()
		go func() { l.wg.Wait(); close(l.requests) }()
		for req := range l.requests {
			req.reject("the switch is no longer awaiting a confirm")
		}
	})
}

// Confirm asks the switch awaiting a confirm to keep the system at path, and
// returns the switch's final record.
func (h Host) Confirm(path string) (SwitchRecord, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return SwitchRecord{}, fmt.Errorf("system %s: %w", path, err)
	}
	conn, err := net.DialTimeout("unix", filepath.Join(h.StateDir, confirmSocket), confirmIOTimeout)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return SwitchRecord{}, errors.New("no switch is awaiting a confirm")
	}
	if err != nil {
		return SwitchRecord{}, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(confirmIOTimeout))
	if _, err := fmt.Fprintf(conn, "%s\n", resolved); err != nil {
		return SwitchRecord{}, err
	}
	var rep confirmReply
	if err := json.NewDecoder(conn).Decode(&rep); err != nil {
		return SwitchRecord{}, fmt.Errorf("reading the switch's reply: %w", err)
	}
	if rep.Error != "" {
		return SwitchRecord{}, errors.New(rep.Error)
	}
	if rep.Record == nil {
		return SwitchRecord{}, errors.New("the switch replied with no record")
	}
	return *rep.Record, nil
}
