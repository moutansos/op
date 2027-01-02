package parent_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moutansos/op/internal/parent"
	"github.com/moutansos/op/internal/parent/parenttest"
)

const secret = "machine-secret"

func credentialFile(t *testing.T, credential string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "parent-credential")
	if err := parent.WriteCredential(path, credential); err != nil {
		t.Fatal(err)
	}
	return path
}

func startLink(t *testing.T, url, credentialPath string, rejectedRetry time.Duration, handler http.Handler, logs io.Writer) *parent.Link {
	t.Helper()
	if handler == nil {
		handler = http.NotFoundHandler()
	}
	if logs == nil {
		logs = io.Discard
	}
	link, err := parent.New(parent.Options{
		URL: url, CredentialFile: credentialPath, InstanceID: "machine-one", Version: "test",
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	link.Hurry(rejectedRetry)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		link.Run(ctx, func(parent.Channel) *http.Server { return &http.Server{Handler: handler} })
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("link did not stop")
		}
	})
	return link
}

func waitConnected(t *testing.T, link *parent.Link) {
	t.Helper()
	parenttest.Eventually(t, "both channels", func() bool {
		status := link.Status()
		return status.State == parent.StateConnected && status.Bulk == parent.StateConnected
	})
}

func get(client *http.Client, path string) (string, error) {
	response, err := client.Get("http://peer" + path)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

func echoPath(prefix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, prefix+r.URL.Path) })
}

func TestRequestsInBothDirectionsShareOneConnection(t *testing.T) {
	// Every request waits for all the others, so they only finish if the
	// streams really are concurrent.
	const each = 20
	var together sync.WaitGroup
	together.Add(2 * each)
	wait := func(prefix string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			together.Done()
			together.Wait()
			fmt.Fprint(w, prefix+r.URL.Path)
		})
	}
	muxplane := parenttest.New(t, secret, wait("muxplane"))
	link := startLink(t, muxplane.URL, credentialFile(t, secret), time.Hour, wait("op"), nil)
	waitConnected(t, link)

	toOp := muxplane.Client(parent.Interactive)
	toMuxplane := &http.Client{Transport: link.Transport(parent.Interactive)}
	results := make(chan error, 2*each)
	for i := range each {
		for prefix, client := range map[string]*http.Client{"op": toOp, "muxplane": toMuxplane} {
			go func() {
				path := fmt.Sprintf("/%d", i)
				body, err := get(client, path)
				if err == nil && body != prefix+path {
					err = fmt.Errorf("got %q, want %q", body, prefix+path)
				}
				results <- err
			}()
		}
	}
	for range 2 * each {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("streams blocked each other")
		}
	}
	if got := muxplane.Attempts(parent.Interactive); got != 1 {
		t.Fatalf("connections = %d, want 1", got)
	}
	headers := muxplane.Headers()
	if headers.Get(parent.InstanceHeader) != "machine-one" || headers.Get("User-Agent") != "op/test" {
		t.Fatalf("handshake headers = %v", headers)
	}
}

func TestReconnectsAfterDrops(t *testing.T) {
	muxplane := parenttest.New(t, secret, echoPath("muxplane"))
	link := startLink(t, muxplane.URL, credentialFile(t, secret), time.Hour, echoPath("op"), nil)
	for round := 1; round <= 3; round++ {
		waitConnected(t, link)
		if body, err := get(muxplane.Client(parent.Interactive), "/x"); err != nil || body != "op/x" {
			t.Fatalf("round %d: %q, %v", round, body, err)
		}
		if body, err := get(&http.Client{Transport: link.Transport(parent.Interactive)}, "/y"); err != nil || body != "muxplane/y" {
			t.Fatalf("round %d: %q, %v", round, body, err)
		}
		muxplane.Drop()
		parenttest.Eventually(t, "another connection", func() bool { return muxplane.Attempts(parent.Interactive) > round })
	}
}

func TestConnectsOnceMuxplaneStarts(t *testing.T) {
	muxplane := parenttest.New(t, secret, nil)
	muxplane.Refuse(parent.Interactive, http.StatusServiceUnavailable)
	link := startLink(t, muxplane.URL, credentialFile(t, secret), time.Hour, nil, nil)
	parenttest.Eventually(t, "a failed attempt", func() bool {
		status := link.Status()
		return status.State == parent.StateReconnecting && strings.Contains(status.Detail, "HTTP 503")
	})
	if _, err := get(&http.Client{Transport: link.Transport(parent.Interactive)}, "/"); !errors.Is(err, parent.ErrNotConnected) {
		t.Fatalf("request while down: %v", err)
	}
	if got := muxplane.Attempts(parent.Bulk); got != 0 {
		t.Fatalf("bulk dialed %d times before interactive connected", got)
	}
	muxplane.Refuse(parent.Interactive, 0)
	waitConnected(t, link)
}

func TestRevokedCredentialWaitsForAReplacement(t *testing.T) {
	logs := &lockedBuffer{}
	path := credentialFile(t, secret)
	muxplane := parenttest.New(t, secret, nil)
	link := startLink(t, muxplane.URL, path, time.Hour, nil, logs)
	waitConnected(t, link)

	muxplane.SetCredential("second-secret")
	muxplane.CloseWith(parent.Bulk, parent.CloseRevoked)
	muxplane.CloseWith(parent.Interactive, parent.CloseRevoked)
	rejected := func() bool {
		status := link.Status()
		return status.State == parent.StateError && strings.Contains(status.Detail, "rejected this machine's credential")
	}
	parenttest.Eventually(t, "the revoked error", rejected)
	attempts := muxplane.Attempts(parent.Interactive)
	time.Sleep(100 * time.Millisecond)
	if got := muxplane.Attempts(parent.Interactive); got != attempts {
		t.Fatalf("retried a revoked credential %d times", got-attempts)
	}

	// A wrong replacement is tried once, then the right one connects.
	if err := parent.WriteCredential(path, "wrong-secret"); err != nil {
		t.Fatal(err)
	}
	parenttest.Eventually(t, "one attempt with the wrong credential", func() bool {
		return muxplane.Attempts(parent.Interactive) == attempts+1 && rejected()
	})
	if err := parent.WriteCredential(path, "second-secret"); err != nil {
		t.Fatal(err)
	}
	waitConnected(t, link)
	for _, credential := range []string{secret, "second-secret", "wrong-secret"} {
		if strings.Contains(logs.String(), credential) {
			t.Fatalf("credential logged:\n%s", logs.String())
		}
	}
}

func TestReplacingAWorkingCredentialReconnects(t *testing.T) {
	path := credentialFile(t, secret)
	muxplane := parenttest.New(t, secret, nil)
	link := startLink(t, muxplane.URL, path, time.Hour, nil, nil)
	waitConnected(t, link)
	muxplane.SetCredential("second-secret")
	if err := parent.WriteCredential(path, "second-secret"); err != nil {
		t.Fatal(err)
	}
	parenttest.Eventually(t, "a connection with the new credential", func() bool {
		return muxplane.Headers().Get("Authorization") == "Bearer second-secret" && link.Status().State == parent.StateConnected
	})
}

func TestReplacedConnectionDoesNotFightBack(t *testing.T) {
	muxplane := parenttest.New(t, secret, nil)
	link := startLink(t, muxplane.URL, credentialFile(t, secret), time.Hour, nil, nil)
	waitConnected(t, link)
	muxplane.CloseWith(parent.Interactive, parent.CloseReplaced)
	parenttest.Eventually(t, "the replaced error", func() bool {
		return link.Status().State == parent.StateError && strings.Contains(link.Status().Detail, "another op")
	})
	time.Sleep(50 * time.Millisecond)
	if got := muxplane.Attempts(parent.Interactive); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestMissingCredentialIsReportedAndPickedUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "op", "parent-credential")
	muxplane := parenttest.New(t, secret, nil)
	link := startLink(t, muxplane.URL, path, time.Hour, nil, nil)
	parenttest.Eventually(t, "the missing credential error", func() bool {
		return link.Status().State == parent.StateError && strings.Contains(link.Status().Detail, "op parent set-credential")
	})
	if got := muxplane.Attempts(parent.Interactive); got != 0 {
		t.Fatalf("dialed %d times without a credential", got)
	}
	if err := parent.WriteCredential(path, secret); err != nil {
		t.Fatal(err)
	}
	waitConnected(t, link)
}

func TestBulkTrafficDoesNotHoldUpInteractive(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	muxplane := parenttest.New(t, secret, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			// Accept the copy but never read it, so its channel fills.
			<-release
			return
		}
		fmt.Fprint(w, "ok")
	}))
	link := startLink(t, muxplane.URL, credentialFile(t, secret), time.Hour, nil, nil)
	waitConnected(t, link)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for range 4 {
		go func() {
			request, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://peer/copy", io.LimitReader(zeros{}, 1<<30))
			if response, err := link.Transport(parent.Bulk).RoundTrip(request); err == nil {
				response.Body.Close()
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	client := &http.Client{Transport: link.Transport(parent.Interactive), Timeout: 2 * time.Second}
	if body, err := get(client, "/status"); err != nil || body != "ok" {
		t.Fatalf("interactive request during a copy: %q, %v", body, err)
	}
}

func TestLosingBulkKeepsTheMachineConnected(t *testing.T) {
	muxplane := parenttest.New(t, secret, nil)
	muxplane.Refuse(parent.Bulk, http.StatusNotFound)
	link := startLink(t, muxplane.URL, credentialFile(t, secret), time.Hour, nil, nil)
	parenttest.Eventually(t, "only interactive", func() bool {
		status := link.Status()
		return status.State == parent.StateConnected && status.Bulk == parent.StateReconnecting && status.BulkDetail != ""
	})
}

func TestRedirectsDoNotReceiveTheCredential(t *testing.T) {
	var followed bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer elsewhere.Close()
	server := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
	defer server.Close()
	link := startLink(t, server.URL, credentialFile(t, secret), time.Hour, nil, nil)
	parenttest.Eventually(t, "the redirect error", func() bool { return strings.Contains(link.Status().Detail, "HTTP 307") })
	if followed {
		t.Fatal("followed a redirect")
	}
}

func TestPlainHTTPIsOnlyForPrivateAddresses(t *testing.T) {
	for address, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "10.1.2.3": true, "192.168.1.9": true, "172.16.0.1": true,
		"100.100.1.1": true, "fd00::1": true, "fe80::1": true, "::ffff:10.0.0.1": true,
		"8.8.8.8": false, "172.32.0.1": false, "100.128.0.1": false, "2606:4700::1": false,
		"::ffff:8.8.8.8": false, "0.0.0.0": false,
	} {
		if got := parent.PrivateAddress(netip.MustParseAddr(address)); got != want {
			t.Errorf("private(%s) = %v, want %v", address, got, want)
		}
	}
	for url, valid := range map[string]bool{
		"https://muxplane.example": true, "https://8.8.8.8/base": true, "http://10.0.0.4:8080": true,
		"http://muxplane.lan": true, "http://8.8.8.8": false, "http://[2606:4700::1]:80": false,
		"ftp://muxplane.example": false, "https://user:pass@muxplane.example": false,
		"https://muxplane.example?token=x": false, "muxplane.example": false, "https://": false,
	} {
		if err := parent.ValidateURL(url); (err == nil) != valid {
			t.Errorf("ValidateURL(%q) = %v", url, err)
		}
	}
}

func TestCredentialFile(t *testing.T) {
	path := credentialFile(t, "  "+secret+"\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
	if got, err := parent.ReadCredential(path); err != nil || got != secret {
		t.Fatalf("credential = %q, %v", got, err)
	}
	for mode, valid := range map[os.FileMode]bool{0o400: true, 0o440: true, 0o644: false, 0o660: false, 0o604: false} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := parent.ReadCredential(path); (err == nil) != valid {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
	for _, bad := range []string{"", " \n", "two words", "line\nbreak", "caf\u00e9"} {
		if err := parent.WriteCredential(path, bad); err == nil {
			t.Errorf("stored %q", bad)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := parent.ReadCredential(path); got != secret {
		t.Fatal("a rejected replacement changed the stored credential")
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
