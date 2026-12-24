// Package activator is kest-activate, the program a kest-managed NixOS host
// runs to switch its system. kest talks to it through verbs that print JSON.
package activator

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// ProtocolVersion is bumped on any change to a verb's arguments or output
// that an older kest can't read; adding an optional output field is not one.
const ProtocolVersion = 1

// Features name the switch flags and verbs an activator takes, so a kest can tell before it passes one. They are not a protocol bump:
// an older kest never passes them, and an older activator refuses them with exit 2 before anything runs.
const (
	// FeatureBoot is `switch --boot`.
	FeatureBoot = "switch-boot"
	// FeatureGeneration is `switch --generation <n>`.
	FeatureGeneration = "switch-generation"
	// FeatureSave is the `save` verb, and a switch that drops the saved root once it switched to the saved system.
	FeatureSave = "save"
)

// VersionOutput is what `kest-activate version` prints. An activator without Features takes none of them.
type VersionOutput struct {
	Protocol int      `json:"protocol"`
	Features []string `json:"features,omitempty"`
}

const usage = "usage: kest-activate version\n       kest-activate switch [--boot] [--generation <n>] <path>\n       kest-activate confirm <path>\n       kest-activate save <path>\n       kest-activate record < request.json\n       kest-activate record --read\n"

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
		if err := json.NewEncoder(stdout).Encode(VersionOutput{Protocol: ProtocolVersion, Features: []string{FeatureBoot, FeatureGeneration, FeatureSave}}); err != nil {
			_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
			return 1
		}
		return 0
	case "switch":
		to, opts, err := parseSwitchArgs(args[1:])
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "kest-activate: %v\n%s", err, usage)
			return 2
		}
		return h.switchVerb(to, opts, stdout, stderr)
	case "confirm":
		if len(args) != 2 {
			_, _ = fmt.Fprint(stderr, usage)
			return 2
		}
		return h.confirmVerb(args[1], stdout, stderr)
	case "save":
		if len(args) != 2 {
			_, _ = fmt.Fprint(stderr, usage)
			return 2
		}
		path, err := h.Save(args[1])
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "kest-activate:", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, path)
		return 0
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
func (h Host) switchVerb(to string, opts SwitchOptions, stdout, stderr io.Writer) int {
	rec, err := h.Switch(to, opts, stderr)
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

// parseSwitchArgs reads `switch [--boot] [--generation <n>] <path>`.
func parseSwitchArgs(args []string) (string, SwitchOptions, error) {
	var opts SwitchOptions
	var paths []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--boot":
			opts.Boot = true
		case "--generation":
			if i+1 == len(args) {
				return "", opts, errors.New("--generation needs a number")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return "", opts, fmt.Errorf("--generation %q is not a generation number", args[i])
			}
			opts.Generation = n
		default:
			paths = append(paths, args[i])
		}
	}
	if len(paths) != 1 {
		return "", opts, errors.New("switch takes one path")
	}
	return paths[0], opts, nil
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
