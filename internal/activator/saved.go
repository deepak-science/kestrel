package activator

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const (
	// savedRoot is the GC root `save` keeps for the system a diff --save built, one per host.
	savedRoot = "saved"
	// savedLock serialises a save with a switch's drop of the root, so a drop never removes a newer save's root.
	savedLock = "saved.lock"
)

// Save makes the GC root in GCRootDir point at the system path, replacing the one an earlier save made, and returns the resolved path.
func (h Host) Save(path string) (string, error) {
	if h.GCRootDir == "" {
		return "", errors.New("no GC-root directory to keep the saved root in")
	}
	resolved, _, err := h.checkSystem(path)
	if err != nil {
		return "", err
	}
	unlock, err := h.lockSaved()
	if err != nil {
		return "", err
	}
	defer unlock()
	tmp := filepath.Join(h.GCRootDir, fmt.Sprintf(".%s-%d", savedRoot, os.Getpid()))
	_ = os.Remove(tmp)
	if err := os.Symlink(resolved, tmp); err != nil {
		return "", fmt.Errorf("rooting %s: %w", resolved, err)
	}
	if err := os.Rename(tmp, filepath.Join(h.GCRootDir, savedRoot)); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("rooting %s: %w", resolved, err)
	}
	return resolved, nil
}

// dropSaved removes the saved root when it points at path, which the system profile roots once switched to.
// It reports whether it removed one.
func (h Host) dropSaved(path string) (bool, error) {
	if h.GCRootDir == "" {
		return false, nil
	}
	unlock, err := h.lockSaved()
	if err != nil {
		return false, err
	}
	defer unlock()
	link := filepath.Join(h.GCRootDir, savedRoot)
	target, err := os.Readlink(link)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case target != path:
		return false, nil
	}
	return true, os.Remove(link)
}

func (h Host) lockSaved() (func(), error) {
	f, err := os.OpenFile(filepath.Join(h.StateDir, savedLock), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("locking the saved root: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("locking the saved root: %w", err)
	}
	return func() { _ = f.Close() }, nil
}
