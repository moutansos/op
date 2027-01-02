//go:build !windows

package ptyclient

import (
	"os/exec"
	"testing"
	"time"
)

func TestCloseEndsABlockedWrite(t *testing.T) {
	terminal, err := Start(exec.Command("sleep", "60"), 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	written := make(chan error, 1)
	go func() {
		_, err := terminal.Write(make([]byte, 1<<20))
		written <- err
	}()
	select {
	case err := <-written:
		t.Fatalf("the write did not block: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := terminal.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-written:
		if err == nil {
			t.Fatal("the write succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write is still blocked")
	}
}
