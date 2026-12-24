package nixhost

import (
	"context"
	"errors"
	"fmt"
)

// SavedRoot is the GC root `kest-activate save` keeps on a host for the system a diff --save built, one per host.
const SavedRoot = "/nix/var/nix/gcroots/kest/saved"

// SaveRoot points the host's saved root at storePath through `sudo kest-activate save`, replacing the one an earlier save made.
func (h Host) SaveRoot(ctx context.Context, storePath string) error {
	if !IsStorePath(storePath) {
		return fmt.Errorf("%q is not a store path", storePath)
	}
	_, err := h.SSH(ctx, "sudo", "-n", Activator, "save", storePath)
	return err
}

// HasPath reports whether storePath is in the host's store.
func (h Host) HasPath(ctx context.Context, storePath string) (bool, error) {
	if !IsStorePath(storePath) {
		return false, fmt.Errorf("%q is not a store path", storePath)
	}
	out, err := h.SSH(ctx, "test", "-e", storePath)
	switch {
	case err == nil:
		return true, nil
	case out.ExitCode == 1 && !errors.Is(err, ErrUnreachable):
		return false, nil
	}
	return false, err
}
