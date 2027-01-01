package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moutansos/op/internal/config"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/parent"
	"github.com/moutansos/op/internal/parent/parenttest"
	"github.com/moutansos/op/internal/server"
	"github.com/moutansos/op/internal/tui"
)

func TestDashboardHostsAuthenticatedStateAndStopsOnExit(t *testing.T) {
	for _, args := range [][]string{{"dashboard"}, {"--no-target"}} {
		t.Run(args[0], func(t *testing.T) {
			runtime := newTestRuntime()
			runtime.service.ensureResult.StartDashboard = true
			options := runtime.options()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			address := listener.Addr().String()
			listener.Close()
			load := options.LoadConfig
			options.LoadConfig = func(path string) (config.LoadResult, error) {
				result, err := load(path)
				result.Config.Server.Enabled = true
				result.Config.Server.Listen = address
				result.Config.Server.Token = "config-token"
				return result, err
			}
			options.RunServer = runServer
			options.ReadFile = func(string) ([]byte, error) { return nil, errors.New("token file should not be read") }
			uiRan := false
			options.RunTUI = func(ctx context.Context, _ domain.Service, _ tui.Options) error {
				uiRan = true
				client := &http.Client{Timeout: time.Second}
				for _, token := range []string{"", "config-token"} {
					request, _ := http.NewRequestWithContext(ctx, "GET", "http://"+address+"/v1/state", nil)
					if token != "" {
						request.Header.Set("Authorization", "Bearer "+token)
					}
					response, err := client.Do(request)
					if err != nil {
						return err
					}
					if token == "" {
						if response.StatusCode != 401 {
							t.Errorf("unauthenticated status = %d", response.StatusCode)
						}
					} else {
						var body struct {
							InstanceID string `json:"instanceId"`
						}
						if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						if response.StatusCode != 200 || body.InstanceID != "test-instance" {
							t.Errorf("state: status %d, %+v", response.StatusCode, body)
						}
					}
					response.Body.Close()
				}
				client.CloseIdleConnections()
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if code := Run(ctx, args, options); code != 0 {
				t.Fatalf("exit %d: %s", code, runtime.stderr.String())
			}
			if !uiRan {
				t.Fatal("dashboard not started")
			}
			conn, err := net.DialTimeout("tcp", address, time.Second)
			if err == nil {
				conn.Close()
				t.Fatal("server survived dashboard exit")
			}
		})
	}
}

func TestDashboardOccupiedPortKeepsUIWithoutPublishing(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	runtime := newTestRuntime()
	options := runtime.options()
	load := options.LoadConfig
	options.LoadConfig = func(path string) (config.LoadResult, error) {
		result, err := load(path)
		result.Config.Server.Enabled = true
		result.Config.Server.Listen = listener.Addr().String()
		return result, err
	}
	started := false
	options.RunServer = func(ctx context.Context, service domain.Service, opts server.Options) error {
		ready := opts.OnListening
		opts.OnListening = func() { started = true; ready() }
		return runServer(ctx, service, opts)
	}
	if code := Run(context.Background(), []string{"dashboard"}, options); code != 0 {
		t.Fatalf("exit %d: %s", code, runtime.stderr.String())
	}
	if runtime.tuiCalls != 1 || started {
		t.Fatalf("UI calls=%d, publisher started=%v", runtime.tuiCalls, started)
	}
}

func TestDashboardServerFailureCancelsUI(t *testing.T) {
	runtime := newTestRuntime()
	options := runtime.options()
	load := options.LoadConfig
	options.LoadConfig = func(path string) (config.LoadResult, error) {
		result, err := load(path)
		result.Config.Server.Enabled = true
		return result, err
	}
	uiStarted := make(chan struct{})
	options.RunServer = func(ctx context.Context, _ domain.Service, opts server.Options) error {
		opts.OnListening()
		<-uiStarted
		return errors.New("listener failed")
	}
	options.RunTUI = func(ctx context.Context, _ domain.Service, _ tui.Options) error {
		close(uiStarted)
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if code := Run(ctx, []string{"dashboard"}, options); code == 0 {
		t.Fatal("server error lost")
	}
}

func TestDashboardShowsTheMuxplaneConnection(t *testing.T) {
	credential := filepath.Join(t.TempDir(), "credential")
	if err := parent.WriteCredential(credential, "machine-secret"); err != nil {
		t.Fatal(err)
	}
	muxplane := parenttest.New(t, "machine-secret", nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	configure := func(hosting bool) (*testRuntime, Options) {
		runtime := newTestRuntime()
		options := runtime.options()
		load := options.LoadConfig
		options.LoadConfig = func(path string) (config.LoadResult, error) {
			result, err := load(path)
			result.Config.Server.Enabled = hosting
			result.Config.Server.Listen = address
			result.Config.Server.Parent = config.ParentConfig{URL: muxplane.URL, CredentialFile: credential}
			return result, err
		}
		options.RunServer = runServer
		options.HTTPClient = http.DefaultClient
		return runtime, options
	}
	connected := func(status func() tui.ParentLink) {
		t.Helper()
		if status == nil {
			t.Fatal("dashboard has no connection indicator")
		}
		parenttest.Eventually(t, "the connected indicator", func() bool { return status().State == "connected" })
	}
	owner, options := configure(true)
	options.RunTUI = func(_ context.Context, _ domain.Service, hosting tui.Options) error {
		connected(hosting.ParentStatus)
		// A dashboard that does not host the server reads the host's state
		// instead of opening a second connection that would replace it.
		other, otherOptions := configure(false)
		otherOptions.RunTUI = func(_ context.Context, _ domain.Service, watching tui.Options) error {
			connected(watching.ParentStatus)
			return nil
		}
		if code := Run(context.Background(), []string{"dashboard"}, otherOptions); code != 0 {
			t.Errorf("exit %d: %s", code, other.stderr.String())
		}
		for _, args := range [][]string{{"parent", "status"}, {"serve", "--check"}} {
			runtime, options := configure(false)
			if code := Run(context.Background(), args, options); code != 0 {
				t.Errorf("%v: exit %d: %s", args, code, runtime.stderr.String())
			}
			if !strings.Contains(runtime.stdout.String(), muxplane.URL+": connected since") {
				t.Errorf("%v printed %q", args, runtime.stdout.String())
			}
			if args[0] == "parent" && !strings.Contains(runtime.stdout.String(), "instance ID: test-instance") {
				t.Errorf("status lacks the instance ID: %q", runtime.stdout.String())
			}
		}
		return nil
	}
	if code := Run(context.Background(), []string{"dashboard"}, options); code != 0 {
		t.Fatalf("exit %d: %s", code, owner.stderr.String())
	}
	if got := muxplane.Attempts(parent.Interactive); got != 1 {
		t.Fatalf("connections = %d, want 1", got)
	}
}

func TestParentStatusWithoutAServer(t *testing.T) {
	runtime := newTestRuntime()
	options := runtime.options()
	options.HTTPClient = http.DefaultClient
	load := options.LoadConfig
	options.LoadConfig = func(path string) (config.LoadResult, error) {
		result, err := load(path)
		result.Config.Server.Listen = "127.0.0.1:1"
		result.Config.Server.Parent = config.ParentConfig{URL: "https://muxplane.example", CredentialFile: filepath.Join(t.TempDir(), "none")}
		return result, err
	}
	// A problem with the connection must not stop op serve from starting.
	if code := Run(context.Background(), []string{"serve", "--check"}, options); code != 0 {
		t.Fatalf("exit %d: %s", code, runtime.stderr.String())
	}
	for _, want := range []string{"configuration OK", "op serve is not running", "op parent set-credential"} {
		if !strings.Contains(runtime.stdout.String(), want) {
			t.Errorf("output lacks %q: %s", want, runtime.stdout.String())
		}
	}
}

func TestSetParentCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "op", "credential")
	run := func(stdin string, args ...string) (int, *testRuntime) {
		runtime := newTestRuntime()
		runtime.stdin = strings.NewReader(stdin)
		options := runtime.options()
		load := options.LoadConfig
		options.LoadConfig = func(explicit string) (config.LoadResult, error) {
			result, err := load(explicit)
			result.Config.Server.Parent.CredentialFile = path
			return result, err
		}
		return Run(context.Background(), append([]string{"parent", "set-credential"}, args...), options), runtime
	}
	if code, _ := run("", "machine-secret"); code != 2 {
		t.Fatalf("credential argument: exit %d", code)
	}
	if code, _ := run("\n"); code == 0 {
		t.Fatal("stored an empty credential")
	}
	code, runtime := run("machine-secret\n")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, runtime.stderr.String())
	}
	if got, err := parent.ReadCredential(path); err != nil || got != "machine-secret" {
		t.Fatalf("stored %q, %v", got, err)
	}
	if strings.Contains(runtime.stdout.String()+runtime.stderr.String(), "machine-secret") {
		t.Fatal("credential printed")
	}
}

func TestDashboardKeepsNotificationLogsOffTheTerminal(t *testing.T) {
	runtimeDir := t.TempDir()
	runtime := newTestRuntime()
	runtime.lookup["XDG_RUNTIME_DIR"] = runtimeDir
	options := runtime.options()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	load := options.LoadConfig
	options.LoadConfig = func(path string) (config.LoadResult, error) {
		result, err := load(path)
		result.Config.Server.Enabled = true
		result.Config.Server.Listen = address
		result.Config.Server.Token = "config-token"
		result.Config.Notifications.Enabled = true
		result.Config.Notifications.OpenCode2.Enabled = true
		result.Config.Notifications.OpenCode2.BaseURL = "http://127.0.0.1:1"
		result.Config.Notifications.OpenCode2.Password = "pw"
		return result, err
	}
	options.RunServer = runServer
	options.RunTUI = func(ctx context.Context, _ domain.Service, _ tui.Options) error {
		logPath := filepath.Join(runtimeDir, "op", "dashboard.log")
		deadline := time.After(3 * time.Second)
		for {
			body, err := os.ReadFile(logPath)
			if err == nil && strings.Contains(string(body), "opencode2 sse disconnected") {
				return nil
			}
			select {
			case <-deadline:
				t.Fatalf("dashboard.log = %q (read %v), stderr = %q", body, err, runtime.stderr.String())
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if code := Run(ctx, []string{"dashboard"}, options); code != 0 {
		t.Fatalf("exit %d: %s", code, runtime.stderr.String())
	}
	if strings.Contains(runtime.stderr.String(), "level=") || strings.Contains(runtime.stderr.String(), "opencode2") {
		t.Fatalf("stderr leaked dashboard logs:\n%s", runtime.stderr.String())
	}
}

func TestConfiguredAPITokenPrecedence(t *testing.T) {
	for _, env := range []string{"", "env-token"} {
		runtime := newTestRuntime()
		runtime.lookup["OP_API_TOKEN"] = env
		options := runtime.options()
		load := options.LoadConfig
		options.LoadConfig = func(path string) (config.LoadResult, error) {
			result, err := load(path)
			result.Config.Server.Token = " config-token \n"
			return result, err
		}
		options.ReadFile = func(string) ([]byte, error) { return nil, errors.New("token file should not be read") }
		if code := Run(context.Background(), []string{"serve"}, options); code != 0 {
			t.Fatalf("exit %d: %s", code, runtime.stderr.String())
		}
		want := env
		if want == "" {
			want = "config-token"
		}
		if runtime.serverOptions.Token != want {
			t.Fatalf("token=%q, want %q", runtime.serverOptions.Token, want)
		}
	}
}

func TestServerInvalidTLSDoesNotStartRuntime(t *testing.T) {
	started := false
	options := server.DefaultOptions()
	options.ListenAddress = "127.0.0.1:0"
	options.Token = "token"
	options.TLSCertFile = filepath.Join(t.TempDir(), "missing-cert")
	options.TLSKeyFile = filepath.Join(t.TempDir(), "missing-key")
	options.OnListening = func() { started = true }
	if err := runServer(context.Background(), &fakeService{}, options); err == nil {
		t.Fatal("invalid TLS accepted")
	}
	if started {
		t.Fatal("runtime started before TLS initialization succeeded")
	}
}
