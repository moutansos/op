//go:build !windows

package herdr

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/ptyclient"
)

// TestMain lets the test binary stand in for herdr.exe.
func TestMain(m *testing.M) {
	if os.Getenv("OP_FAKE_HERDR") != "" {
		fakeHerdr()
		return
	}
	os.Exit(m.Run())
}

// fakeHerdr draws how it was started, then its input and its size as they come.
func fakeHerdr() {
	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	size := func() string {
		rows, cols, err := pty.Getsize(os.Stdin)
		return fmt.Sprintf("size %dx%d %v\n", cols, rows, err)
	}
	fmt.Printf("args %q nested %s %s", os.Args[1:], os.Getenv("HERDR_ENV"), size())
	go func() {
		for range resized {
			fmt.Print(size())
		}
	}()
	key := make([]byte, 1)
	for {
		if _, err := os.Stdin.Read(key); err != nil {
			os.Exit(4)
		}
		switch key[0] {
		case 'q':
			return
		case 'x':
			os.Exit(1)
		}
		fmt.Printf("key %d\n", key[0])
	}
}

func attachFake(t *testing.T) *ptyclient.Terminal {
	t.Helper()
	t.Setenv("OP_FAKE_HERDR", "1")
	t.Setenv("HERDR_ENV", "1")
	terminal, err := Client{Executable: os.Args[0], Session: "work"}.Attach(100, 30)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { terminal.Close() })
	expectOutput(t, terminal, `args ["--session" "work"] nested 0 size 100x30 <nil>`+"\n")
	return terminal
}

func expectOutput(t *testing.T, terminal *ptyclient.Terminal, want string) {
	t.Helper()
	timer := time.AfterFunc(5*time.Second, func() { terminal.Close() })
	defer timer.Stop()
	got := make([]byte, len(want))
	if n, err := io.ReadFull(terminal, got); err != nil || string(got) != want {
		t.Fatalf("read %q, %v; want %q", got[:n], err, want)
	}
}

func TestAttachRunsTheWholeClient(t *testing.T) {
	terminal := attachFake(t)
	// Ctrl-C has to reach Herdr, not end its client.
	if _, err := terminal.Write([]byte("\r\x03")); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, terminal, "key 13\nkey 3\n")
	if err := terminal.Resize(120, 40); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, terminal, "size 120x40 <nil>\n")
	if err := terminal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := terminal.Resize(80, 24); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("resize after close: %v", err)
	}
}

func TestAttachReportsHowTheClientEnded(t *testing.T) {
	for input, fails := range map[string]bool{"q": false, "x": true} {
		terminal := attachFake(t)
		if _, err := terminal.Write([]byte(input)); err != nil {
			t.Fatal(err)
		}
		if reason, err := terminal.Wait(); reason != "detached" || (err != nil) != fails {
			t.Errorf("%s: ended with %q, %v", input, reason, err)
		}
	}
}

func TestAttachWithoutHerdr(t *testing.T) {
	if _, err := (Client{Executable: "no-such-herdr"}).Attach(80, 24); domain.CodeOf(err) != domain.ErrorCodeDependency {
		t.Fatalf("Attach() error = %v", err)
	}
}
