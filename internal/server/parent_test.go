package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/parent"
	"github.com/moutansos/op/internal/parent/parenttest"
)

type logBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// serveWithParent runs a real op server with a loopback listener, connected
// to muxplane, and returns its base URL and logs.
func serveWithParent(t *testing.T, muxplane *parenttest.Muxplane, service domain.Service, configure ...func(*Options)) (string, *logBuffer) {
	t.Helper()
	address, logs, _ := startWithParent(t, muxplane, service, configure...)
	return address, logs
}

func startWithParent(t *testing.T, muxplane *parenttest.Muxplane, service domain.Service, configure ...func(*Options)) (string, *logBuffer, *Server) {
	t.Helper()
	credential := filepath.Join(t.TempDir(), "credential")
	if err := parent.WriteCredential(credential, "machine-secret"); err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	link, err := parent.New(parent.Options{URL: muxplane.URL, CredentialFile: credential, InstanceID: "machine-one"})
	if err != nil {
		t.Fatal(err)
	}
	options := DefaultOptions()
	options.Token, options.Parent = testToken, link
	options.Logger = slog.New(slog.NewTextHandler(logs, nil))
	for _, apply := range configure {
		apply(&options)
	}
	server, err := NewServer(service, options)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		<-done
	})
	parenttest.Eventually(t, "the connection", func() bool {
		return link.Status().State == parent.StateConnected && link.Status().Bulk == parent.StateConnected
	})
	return "http://" + listener.Addr().String(), logs, server
}

func send(t *testing.T, client *http.Client, method, url, body string, headers map[string]string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(data)
}

func TestMuxplaneUsesTheAPIWithoutATokenAndIsLogged(t *testing.T) {
	muxplane := parenttest.New(t, "machine-secret", nil)
	service := &fakeService{openProject: func(_ context.Context, request domain.OpenProjectRequest) (domain.OpenProjectResult, error) {
		return domain.OpenProjectResult{Project: domain.Project{ID: request.ProjectID}}, nil
	}}
	address, logs := serveWithParent(t, muxplane, service)
	client := muxplane.Client(parent.Interactive)
	if status, body := send(t, client, http.MethodGet, "http://op/v1/projects", "", nil); status != http.StatusOK || !strings.Contains(body, `"projects"`) {
		t.Fatalf("projects: %d %s", status, body)
	}
	if strings.Contains(logs.String(), "request through muxplane") {
		t.Fatalf("logged muxplane's own polling:\n%s", logs)
	}
	status, body := send(t, client, http.MethodPost, "http://op/v1/projects/repo/open", "{}", map[string]string{
		"Content-Type": "application/json", parent.CallerMachineHeader: "devbox", parent.CallerSessionHeader: "ses_1",
	})
	if status != http.StatusOK {
		t.Fatalf("open: %d %s", status, body)
	}
	parenttest.Eventually(t, "the log line", func() bool { return strings.Contains(logs.String(), "request through muxplane") })
	for _, want := range []string{"machine=devbox", "session=ses_1", "path=/v1/projects/repo/open", "status=200"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %s:\n%s", want, logs)
		}
	}
	// Naming a caller on the ordinary listener does not replace the token.
	if status, _ := send(t, http.DefaultClient, http.MethodGet, address+"/v1/projects", "", map[string]string{parent.CallerMachineHeader: "devbox"}); status != http.StatusUnauthorized {
		t.Fatalf("listener without a token: %d", status)
	}
}

func TestLocalCommandsReachMuxplane(t *testing.T) {
	seen := make(chan *http.Request, 1)
	muxplane := parenttest.New(t, "machine-secret", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen <- r
		w.WriteHeader(http.StatusTeapot)
		fmt.Fprintf(w, "got %s", body)
	}))
	address, _ := serveWithParent(t, muxplane, &fakeService{})
	headers := map[string]string{"Authorization": "Bearer " + testToken, parent.CallerMachineHeader: "someone-else"}
	status, body := send(t, http.DefaultClient, http.MethodPut, address+"/v1/parent/request/api/files/a%2Fb?block=1", "data", headers)
	if status != http.StatusTeapot || body != "got data" {
		t.Fatalf("%d %s", status, body)
	}
	request := <-seen
	if request.Method != http.MethodPut || request.RequestURI != "/api/files/a%2Fb?block=1" {
		t.Fatalf("muxplane saw %s %s", request.Method, request.RequestURI)
	}
	if request.Header.Get("Authorization") != "" || request.Header.Get(parent.CallerMachineHeader) != "" {
		t.Fatalf("leaked headers: %v", request.Header)
	}
	if status, _ := send(t, http.DefaultClient, http.MethodGet, address+"/v1/parent/request/api/x", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("without a token: %d", status)
	}
	// muxplane must not be able to bounce one machine's request off another.
	if status, _ := send(t, muxplane.Client(parent.Interactive), http.MethodGet, "http://op/v1/parent/request/api/x", "", nil); status != http.StatusForbidden {
		t.Fatalf("request from muxplane: %d", status)
	}
}

func TestTruncatedMuxplaneResponseIsNotPassedOffAsComplete(t *testing.T) {
	muxplane := parenttest.New(t, "machine-secret", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "partial")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}))
	address, _ := serveWithParent(t, muxplane, &fakeService{})
	request, _ := http.NewRequest(http.MethodGet, address+"/v1/parent/request/file", nil)
	request.Header.Set("Authorization", "Bearer "+testToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if body, err := io.ReadAll(response.Body); err == nil {
		t.Fatalf("truncated response read as complete: %q", body)
	}
}

func TestOnlyThisMachineMaySendRequestsToMuxplane(t *testing.T) {
	local := &net.TCPAddr{IP: net.ParseIP("10.0.0.4"), Port: 8787}
	for remote, want := range map[string]bool{
		"127.0.0.1:5000": true, "[::1]:5000": true, "10.0.0.4:5000": true,
		"10.0.0.5:5000": false, "yamux-remote": false,
	} {
		request, _ := http.NewRequest(http.MethodGet, "/", nil)
		request.RemoteAddr = remote
		request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, net.Addr(local)))
		if got := fromThisMachine(request); got != want {
			t.Errorf("fromThisMachine(%s) = %v, want %v", remote, got, want)
		}
	}
}

func TestParentRoutesWithoutAConnection(t *testing.T) {
	handler := newTestHandler(t, &fakeService{}, nil)
	if response := request(handler, http.MethodGet, "/v1/parent", "", testToken, ""); response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"state":""}` {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	if response := request(handler, http.MethodGet, "/v1/parent", "", "", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("status without a token: %d", response.Code)
	}
}
