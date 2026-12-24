package nixhost

import (
	"context"
	"errors"
	"testing"
)

func TestSaveRoot(t *testing.T) {
	f := ok(sysB + "\n")
	if err := (Host{Dest: "myapp-vm", Run: f}).SaveRoot(context.Background(), sysB); err != nil {
		t.Fatal(err)
	}
	if remote := f.calls[0].Args[len(f.calls[0].Args)-1]; remote != "sudo -n "+Activator+" save "+sysB {
		t.Errorf("remote command %q", remote)
	}
	if err := (Host{Dest: "myapp-vm", Run: ok("")}).SaveRoot(context.Background(), "/tmp/x"); err == nil {
		t.Error("not a store path: no error")
	}
}

func TestHasPath(t *testing.T) {
	f := ok("")
	if has, err := (Host{Dest: "myapp-vm", Run: f}).HasPath(context.Background(), sysB); err != nil || !has {
		t.Errorf("present: %v, %v", has, err)
	}
	if remote := f.calls[0].Args[len(f.calls[0].Args)-1]; remote != "test -e "+sysB {
		t.Errorf("remote command %q", remote)
	}
	if has, err := (Host{Dest: "myapp-vm", Run: exit(1, "")}).HasPath(context.Background(), sysB); err != nil || has {
		t.Errorf("gone: %v, %v", has, err)
	}
	if _, err := (Host{Dest: "myapp-vm", Run: exit(255, "Connection refused")}).HasPath(context.Background(), sysB); !errors.Is(err, ErrUnreachable) {
		t.Errorf("unreachable: %v", err)
	}
}
