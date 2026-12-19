// Package activator is kest-activate, the program a kest-managed NixOS host
// runs to switch its system. kest talks to it through verbs that print JSON.
package activator

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ProtocolVersion is bumped on any change to a verb's arguments or output
// that an older kest can't read; adding an optional output field is not one.
const ProtocolVersion = 1

// VersionOutput is what `kest-activate version` prints.
type VersionOutput struct {
	Protocol int `json:"protocol"`
}

const usage = "usage: kest-activate version\n       kest-activate switch <path>\n       kest-activate confirm <path>\n       kest-activate record < request.json\n       kest-activate record --read\n"

// Run executes one verb and returns the process exit code.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return defaultHost(stderr).run(args, stdin, stdout, stderr)
}

func (h Host) run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version":
		if len(args) != 1 {
			_, _ = fmt.Fprint(stderr, usage)
			return 2
		}
		if err := json.NewEncoder(stdout).Encode(VersionOutput{Protocol: ProtocolVersion}); err != nil {
			_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
			return 1
		}
		return 0
	case "switch":
		if len(args) != 2 {
			_, _ = fmt.Fprint(stderr, usage)
			return 2
		}
		return h.switchVerb(args[1], stdout, stderr)
	case "confirm":
		if len(args) != 2 {
			_, _ = fmt.Fprint(stderr, usage)
			return 2
		}
		return h.confirmVerb(args[1], stdout, stderr)
	case "record":
		if len(args) == 2 && args[1] == "--read" {
			return h.recordReadVerb(stdout, stderr)
		}
		if len(args) != 1 {
			_, _ = fmt.Fprint(stderr, usage)
			return 2
		}
		return h.recordVerb(stdin, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "kest-activate: unknown verb %q\n%s", args[0], usage)
		return 2
	}
}

// switchVerb prints the switch record and exits 0 only on a switched outcome.
func (h Host) switchVerb(to string, stdout, stderr io.Writer) int {
	rec, err := h.Switch(to, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
	}
	if rec.State == "" {
		return 1
	}
	if encErr := json.NewEncoder(stdout).Encode(rec); encErr != nil {
		_, _ = fmt.Fprintln(stderr, "kest-activate:", encErr)
		return 1
	}
	if err != nil || rec.Outcome != OutcomeSwitched {
		return 1
	}
	return 0
}

// confirmVerb prints the switch's final record once the confirm is accepted.
func (h Host) confirmVerb(path string, stdout, stderr io.Writer) int {
	rec, err := h.Confirm(path)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(rec); err != nil {
		_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
		return 1
	}
	return 0
}

// recordVerb prints the swap's result. It exits 0 on a swap, ExitLostRace
// when the file changed since the caller read it, and 2 on a malformed request.
func (h Host) recordVerb(stdin io.Reader, stdout, stderr io.Writer) int {
	req, err := readRecordRequest(stdin)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
		if errors.Is(err, errMalformedRequest) {
			return 2
		}
		return 1
	}
	res, err := h.SwapRecord(req)
	if err != nil && !res.Swapped {
		_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
		return 1
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "kest-activate: warning: swapped, but", err)
	}
	if err := json.NewEncoder(stdout).Encode(res); err != nil {
		_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
		return 1
	}
	if !res.Swapped {
		_, _ = fmt.Fprintf(stderr, "kest-activate: %s changed since it was read\n", recordFile)
		return ExitLostRace
	}
	return 0
}

// recordReadVerb prints the record and its hash. A missing file is not an
// error: the hash is empty and it exits 0.
func (h Host) recordReadVerb(stdout, stderr io.Writer) int {
	res, err := h.ReadRecord()
	if err == nil {
		err = json.NewEncoder(stdout).Encode(res)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
		return 1
	}
	return 0
}
