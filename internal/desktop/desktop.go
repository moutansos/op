// Package desktop opens links in the user's browser and copies text to the
// clipboard from a terminal that may run under WSL or inside a tmux popup.
package desktop

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// windowsSystem32 is where WSL mounts the Windows system directory by default,
// for when WSL does not append Windows directories to PATH.
const windowsSystem32 = "/mnt/c/Windows/System32/"

type system struct {
	goos     string
	getenv   func(string) string
	lookPath func(string) (string, error)
	// start launches a program that may keep running, such as a browser.
	start func(name string, args []string) error
	// run runs a program to completion with stdin as its input.
	run func(ctx context.Context, stdin, name string, args []string) error
}

var host = system{goos: runtime.GOOS, getenv: os.Getenv, lookPath: exec.LookPath, start: startDetached, run: runWithInput}

// OpenURL opens an http or https link in the default browser.
func OpenURL(link string) error { return host.openURL(link) }

// CopyText puts text on the clipboard and says where it went.
func CopyText(text string) (string, error) { return host.copyText(context.Background(), text) }

func (s system) wsl() bool {
	return s.goos == "linux" && (s.getenv("WSL_DISTRO_NAME") != "" || s.getenv("WSL_INTEROP") != "")
}

func (s system) openURL(link string) error {
	// Openers such as rundll32 also open files and programs, so only web
	// links are passed on.
	parsed, err := url.Parse(link)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("refusing to open %q: only http and https links are opened", link)
	}
	var failures []string
	for _, command := range s.browsers(link) {
		path, err := s.lookPath(command[0])
		if err != nil {
			continue
		}
		if err := s.start(path, command[1:]); err != nil {
			failures = append(failures, command[0]+": "+err.Error())
			continue
		}
		return nil
	}
	if len(failures) > 0 {
		return fmt.Errorf("could not open the browser: %s", strings.Join(failures, "; "))
	}
	if s.wsl() {
		return errors.New("could not find a way to open the browser; set BROWSER or install wslu")
	}
	return errors.New("could not find a way to open the browser; set BROWSER or install xdg-utils")
}

// browsers lists the commands to try, BROWSER first. BROWSER may list several
// commands separated by colons, each with %s standing for the link.
func (s system) browsers(link string) [][]string {
	var commands [][]string
	for _, entry := range strings.Split(s.getenv("BROWSER"), ":") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		// A path with spaces, such as a Windows browser under /mnt/c.
		if !strings.Contains(entry, "%s") {
			if _, err := s.lookPath(entry); err == nil {
				commands = append(commands, []string{entry, link})
				continue
			}
		}
		fields := strings.Fields(entry)
		substituted := false
		for index, field := range fields {
			if strings.Contains(field, "%s") {
				fields[index], substituted = strings.ReplaceAll(field, "%s", link), true
			}
		}
		if !substituted {
			fields = append(fields, link)
		}
		commands = append(commands, fields)
	}
	switch {
	case s.goos == "darwin":
		commands = append(commands, []string{"open", link})
	case s.goos == "windows":
		commands = append(commands, []string{"rundll32.exe", "url.dll,FileProtocolHandler", link})
	case s.wsl():
		commands = append(commands,
			[]string{"wslview", link},
			[]string{"rundll32.exe", "url.dll,FileProtocolHandler", link},
			[]string{windowsSystem32 + "rundll32.exe", "url.dll,FileProtocolHandler", link},
			[]string{"xdg-open", link})
	default:
		commands = append(commands, []string{"xdg-open", link})
	}
	return commands
}

type clipboardTool struct {
	name  string
	args  []string
	where string
}

func (s system) copyText(ctx context.Context, text string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var tools []clipboardTool
	switch {
	case s.goos == "darwin":
		tools = append(tools, clipboardTool{name: "pbcopy"})
	case s.goos == "windows":
		tools = append(tools, clipboardTool{name: "clip.exe"})
	default:
		if s.wsl() {
			tools = append(tools, clipboardTool{name: "clip.exe"}, clipboardTool{name: windowsSystem32 + "clip.exe"})
		}
		if s.getenv("WAYLAND_DISPLAY") != "" {
			tools = append(tools, clipboardTool{name: "wl-copy"})
		}
		if s.getenv("DISPLAY") != "" {
			tools = append(tools, clipboardTool{name: "xclip", args: []string{"-selection", "clipboard", "-in"}}, clipboardTool{name: "xsel", args: []string{"--clipboard", "--input"}})
		}
	}
	if s.getenv("TMUX") != "" {
		// -w also hands the buffer to the terminal's clipboard when tmux's
		// set-clipboard option allows it.
		tools = append(tools, clipboardTool{name: "tmux", args: []string{"load-buffer", "-w", "-"}, where: "the tmux buffer"})
	}
	var failures []string
	for _, tool := range tools {
		path, err := s.lookPath(tool.name)
		if err != nil {
			continue
		}
		if err := s.run(ctx, text, path, tool.args); err != nil {
			failures = append(failures, tool.name+": "+err.Error())
			continue
		}
		if tool.where == "" {
			return "the clipboard", nil
		}
		return tool.where, nil
	}
	if len(failures) > 0 {
		return "", fmt.Errorf("could not copy: %s", strings.Join(failures, "; "))
	}
	return "", errors.New("could not find a clipboard tool; install wl-clipboard or xclip")
}

// startDetached starts a program in its own session, so closing the popup
// does not close the browser it opens. An opener that fails quickly is an
// error; one still running after a moment is assumed to have worked.
func startDetached(name string, args []string) error {
	cmd := exec.Command(name, args...)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		return nil
	}
}

// runWithInput leaves the output streams unconnected: wl-copy and xclip keep
// serving the clipboard from a child process that would otherwise hold
// them open.
func runWithInput(ctx context.Context, stdin, name string, args []string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	detach(cmd)
	return cmd.Run()
}
