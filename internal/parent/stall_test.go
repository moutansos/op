package parent_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moutansos/op/internal/parent"
	"github.com/moutansos/op/internal/parent/parenttest"
)

// stallingProxy forwards TCP connections until told to stop reading what op
// sends, like a network that goes quiet without closing anything.
type stallingProxy struct {
	address string
	mu      sync.Mutex
	open    chan struct{}
}

func newStallingProxy(t *testing.T, target string) *stallingProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &stallingProxy{address: listener.Addr().String(), open: make(chan struct{})}
	close(proxy.open)
	t.Cleanup(func() { listener.Close(); proxy.resume() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", strings.TrimPrefix(target, "http://"))
			if err != nil {
				client.Close()
				continue
			}
			_ = client.(*net.TCPConn).SetReadBuffer(4 << 10)
			go func() { _, _ = io.Copy(client, server); client.Close(); server.Close() }()
			go func() {
				defer client.Close()
				defer server.Close()
				buffer := make([]byte, 4<<10)
				for {
					proxy.mu.Lock()
					open := proxy.open
					proxy.mu.Unlock()
					<-open
					n, err := client.Read(buffer)
					if err != nil {
						return
					}
					if _, err := server.Write(buffer[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return proxy
}

func (p *stallingProxy) stall() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open = make(chan struct{})
}

func (p *stallingProxy) resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.open:
	default:
		close(p.open)
	}
}

func discardUploads() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, "ok")
	})
}

// upload fills a channel's send queue until ctx ends.
func upload(ctx context.Context, link *parent.Link, name parent.Channel) {
	for range 32 {
		go func() {
			request, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://peer/copy", io.LimitReader(zeros{}, 1<<40))
			if response, err := link.Transport(name).RoundTrip(request); err == nil {
				response.Body.Close()
			}
		}()
	}
}

func TestStoppingDoesNotWaitOutAStalledConnection(t *testing.T) {
	for _, name := range []parent.Channel{parent.Interactive, parent.Bulk} {
		t.Run(string(name), func(t *testing.T) {
			muxplane := parenttest.New(t, secret, discardUploads())
			proxy := newStallingProxy(t, muxplane.URL)
			link, err := parent.New(parent.Options{URL: "http://" + proxy.address, CredentialFile: credentialFile(t, secret), InstanceID: "one", Logger: slog.New(slog.DiscardHandler)})
			if err != nil {
				t.Fatal(err)
			}
			link.Hurry(time.Hour)
			link.WriteTimeout(20 * time.Second)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				link.Run(ctx, func(parent.Channel) *http.Server { return &http.Server{Handler: echoPath("op")} })
			}()
			waitConnected(t, link)
			// Leave several idle streams for shutdown to close.
			var requests sync.WaitGroup
			client := muxplane.Client(name)
			client.Transport.(*http.Transport).MaxIdleConnsPerHost = 8
			for range 8 {
				requests.Add(1)
				go func() { defer requests.Done(); _, _ = get(client, "/idle") }()
			}
			requests.Wait()
			uploads, stopUploads := context.WithCancel(context.Background())
			defer stopUploads()
			upload(uploads, link, name)
			time.Sleep(50 * time.Millisecond)
			proxy.stall()
			time.Sleep(300 * time.Millisecond)

			started := time.Now()
			cancel()
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				// Well over the expected four seconds, for slow machines, but
				// under the 20s write timeout this guards against.
				t.Fatal("stopping waited for the stalled connection")
			}
			t.Logf("stopped in %s", time.Since(started).Round(time.Millisecond))
		})
	}
}

func TestRecoversWhenAcceptingAStreamTimesOut(t *testing.T) {
	muxplane := parenttest.New(t, secret, discardUploads())
	proxy := newStallingProxy(t, muxplane.URL)
	link, err := parent.New(parent.Options{URL: "http://" + proxy.address, CredentialFile: credentialFile(t, secret), InstanceID: "one"})
	if err != nil {
		t.Fatal(err)
	}
	link.Hurry(time.Hour)
	link.WriteTimeout(300 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		link.Run(ctx, func(parent.Channel) *http.Server { return &http.Server{Handler: echoPath("op")} })
	}()
	defer func() { cancel(); <-done }()
	waitConnected(t, link)

	uploads, stopUploads := context.WithCancel(context.Background())
	upload(uploads, link, parent.Interactive)
	time.Sleep(50 * time.Millisecond)
	proxy.stall()
	time.Sleep(100 * time.Millisecond)
	stalled := muxplane.Client(parent.Interactive)
	go func() {
		client := &http.Client{Transport: stalled.Transport, Timeout: 2 * time.Second}
		_, _ = get(client, "/during")
	}()
	time.Sleep(time.Second)
	stopUploads()
	proxy.resume()

	parenttest.Eventually(t, "op to answer muxplane again", func() bool {
		client := &http.Client{Transport: muxplane.Client(parent.Interactive).Transport, Timeout: 300 * time.Millisecond}
		body, err := get(client, "/after")
		return err == nil && body == "op/after"
	})
}

func TestReplacedIsRecognizedDuringUploads(t *testing.T) {
	for range 15 {
		muxplane := parenttest.New(t, secret, discardUploads())
		link := startLink(t, muxplane.URL, credentialFile(t, secret), time.Hour, nil, nil)
		waitConnected(t, link)
		ctx, cancel := context.WithCancel(context.Background())
		upload(ctx, link, parent.Interactive)
		time.Sleep(5 * time.Millisecond)
		muxplane.CloseWith(parent.Interactive, parent.CloseReplaced)
		parenttest.Eventually(t, "the connection to end", func() bool { return link.Status().State != parent.StateConnected && link.Status().Detail != "" })
		cancel()
		if status := link.Status(); status.State != parent.StateError {
			t.Fatalf("replaced connection reported as %+v", status)
		}
	}
}

func TestUppercaseSchemeKeepsThePlainHTTPChecks(t *testing.T) {
	target, err := parent.ConnectURL("HTTP://muxplane.example/base/")
	if err != nil || target != "http://muxplane.example/base"+parent.ConnectPath {
		t.Fatalf("target = %q, %v", target, err)
	}
	if parent.UsesProxy(target) {
		t.Fatal("plain HTTP could send the credential to a proxy")
	}
	if target, _ = parent.ConnectURL("HTTPS://muxplane.example"); !parent.UsesProxy(target) {
		t.Fatal("https ignores the configured proxy")
	}
}
