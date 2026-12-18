// Package activator is kest-activate, the program a kest-managed NixOS host
// runs to switch its system. kest talks to it through verbs that print JSON.
package activator

import (
	"encoding/json"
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

const usage = "usage: kest-activate version\n"

// Run executes one verb and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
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
	default:
		_, _ = fmt.Fprintf(stderr, "kest-activate: unknown verb %q\n%s", args[0], usage)
		return 2
	}
}
