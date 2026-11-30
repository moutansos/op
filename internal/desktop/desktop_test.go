package desktop

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

type fakeSystem struct {
	env       map[string]string
	installed []string
	started   []string
	ran       []string
	input     string
	failing   map[string]bool
}

func (f *fakeSystem) system(goos string) system {
	return system{
		goos:   goos,
		getenv: func(key string) string { return f.env[key] },
		lookPath: func(name string) (string, error) {
			if slices.Contains(f.installed, name) {
				return name, nil
			}
			return "", exec.ErrNotFound
		},
		start: func(name string, args []string) error {
			f.started = append(f.started, strings.Join(append([]string{name}, args...), " "))
			if f.failing[name] {
				return errors.New("exit status 3")
			}
			return nil
		},
		run: func(_ context.Context, stdin, name string, args []string) error {
			f.ran = append(f.ran, strings.Join(append([]string{name}, args...), " "))
			f.input = stdin
			if f.failing[name] {
				return errors.New("exit status 1")
			}
			return nil
		},
	}
}

const link = "https://dev.azure.com/acme/Web/_git/web/pullrequest/9"

func TestOpenURLRefusesAnythingButWebLinks(t *testing.T) {
	fake := &fakeSystem{installed: []string{"xdg-open"}}
	for _, target := range []string{"file:///etc/passwd", "C:\\Windows\\System32\\calc.exe", "javascript:alert(1)", "https://"} {
		if err := fake.system("linux").openURL(target); err == nil {
			t.Errorf("openURL(%q) was allowed", target)
		}
	}
	if len(fake.started) != 0 {
		t.Fatalf("started = %q", fake.started)
	}
}

func TestOpenURLUnderWSLPrefersWslviewThenWindows(t *testing.T) {
	fake := &fakeSystem{env: map[string]string{"WSL_DISTRO_NAME": "Ubuntu"}, installed: []string{"rundll32.exe", "xdg-open"}}
	if err := fake.system("linux").openURL(link); err != nil {
		t.Fatal(err)
	}
	if len(fake.started) != 1 || fake.started[0] != "rundll32.exe url.dll,FileProtocolHandler "+link {
		t.Fatalf("started = %q", fake.started)
	}

	fake = &fakeSystem{env: map[string]string{"WSL_INTEROP": "/run/WSL/1"}, installed: []string{"wslview", "rundll32.exe"}}
	if err := fake.system("linux").openURL(link); err != nil || fake.started[0] != "wslview "+link {
		t.Fatalf("started = %q, err = %v", fake.started, err)
	}
}

func TestOpenURLHonorsBrowserAndFallsBack(t *testing.T) {
	fake := &fakeSystem{
		env:       map[string]string{"BROWSER": "/mnt/c/Program Files/Browser/browser.exe:firefox --new-tab %s"},
		installed: []string{"/mnt/c/Program Files/Browser/browser.exe", "firefox", "xdg-open"},
		failing:   map[string]bool{"/mnt/c/Program Files/Browser/browser.exe": true},
	}
	if err := fake.system("linux").openURL(link); err != nil {
		t.Fatal(err)
	}
	want := []string{"/mnt/c/Program Files/Browser/browser.exe " + link, "firefox --new-tab " + link}
	if !slices.Equal(fake.started, want) {
		t.Fatalf("started = %q, want %q", fake.started, want)
	}

	fake = &fakeSystem{}
	if err := fake.system("linux").openURL(link); err == nil || !strings.Contains(err.Error(), "xdg-utils") {
		t.Fatalf("err = %v", err)
	}
}

func TestCopyTextPicksThePlatformClipboard(t *testing.T) {
	fake := &fakeSystem{env: map[string]string{"WSL_DISTRO_NAME": "Ubuntu", "WAYLAND_DISPLAY": "wayland-0", "TMUX": "/tmp/tmux"}, installed: []string{"clip.exe", "wl-copy", "tmux"}}
	where, err := fake.system("linux").copyText(context.Background(), link)
	if err != nil || where != "the clipboard" || !slices.Equal(fake.ran, []string{"clip.exe"}) || fake.input != link {
		t.Fatalf("where = %q, err = %v, ran = %q, input = %q", where, err, fake.ran, fake.input)
	}

	fake = &fakeSystem{env: map[string]string{"DISPLAY": ":0", "TMUX": "/tmp/tmux"}, installed: []string{"xclip", "tmux"}, failing: map[string]bool{"xclip": true}}
	where, err = fake.system("linux").copyText(context.Background(), link)
	if err != nil || where != "the tmux buffer" || !slices.Equal(fake.ran, []string{"xclip -selection clipboard -in", "tmux load-buffer -w -"}) {
		t.Fatalf("where = %q, err = %v, ran = %q", where, err, fake.ran)
	}

	fake = &fakeSystem{}
	if _, err := fake.system("linux").copyText(context.Background(), link); err == nil {
		t.Fatal("copying without a clipboard tool succeeded")
	}
}
