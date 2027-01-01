package server

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/parent"
)

const parentRequestPrefix = "/v1/parent/request"

type fromParentKey struct{}

func fromParent(r *http.Request) bool { return r.Context().Value(fromParentKey{}) != nil }

func (h *Handler) parentRoutes() {
	h.mux.Handle("GET /v1/parent", h.authenticate(h.parentStatus))
	h.mux.Handle(parentRequestPrefix+"/", h.authenticate(h.parentRequest))
	h.mux.HandleFunc("/v1/parent", methodNotAllowed(http.MethodGet))
}

func (h *Handler) parentStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.options.Parent.Status())
}

// parentRequest sends a local command's request to muxplane as this machine.
func (h *Handler) parentRequest(w http.ResponseWriter, r *http.Request) {
	// Anything else here would let another machine act as this one.
	if fromParent(r) || !fromThisMachine(r) {
		writeError(w, domain.NewError(domain.ErrorCodeForbidden, "server.parent_request", "only commands on this machine can send requests to muxplane", nil))
		return
	}
	if h.options.Parent == nil {
		writeError(w, domain.FieldError(domain.ErrorCodeDependency, "server.parent_request", "server.parent.url", "no muxplane connection is configured"))
		return
	}
	name := parent.Interactive
	if parent.Channel(r.Header.Get(parent.ChannelHeader)) == parent.Bulk {
		name = parent.Bulk
	}
	// The listener's timeouts suit small API calls, not copies.
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})
	proxy := httputil.ReverseProxy{
		Transport:     h.options.Parent.Transport(name),
		FlushInterval: -1,
		ErrorLog:      h.errorLog(),
		ModifyResponse: func(response *http.Response) error {
			if response.Header.Get("Cache-Control") != "" {
				w.Header().Del("Cache-Control")
			}
			return nil
		},
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host, request.Out.Host = "http", "muxplane", "muxplane"
			request.Out.URL.Path = strings.TrimPrefix(request.In.URL.Path, parentRequestPrefix)
			request.Out.URL.RawPath = strings.TrimPrefix(request.In.URL.RawPath, parentRequestPrefix)
			// The op API token is for this server only.
			for _, header := range []string{"Authorization", "Cookie", parent.ChannelHeader, parent.CallerMachineHeader, parent.CallerSessionHeader} {
				request.Out.Header.Del(header)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			message := "the request to muxplane failed"
			if errors.Is(err, parent.ErrNotConnected) {
				message = "not connected to muxplane"
				if detail := h.options.Parent.Status().Detail; detail != "" {
					message += ": " + detail
				}
			}
			writeError(w, domain.NewError(domain.ErrorCodeDependency, "server.parent_request", message, err))
		},
	}
	proxy.ServeHTTP(w, r)
}

// errorLog keeps net/http's own messages off a hosting dashboard's screen.
func (h *Handler) errorLog() *log.Logger {
	if h.options.Logger == nil {
		return log.New(io.Discard, "", 0)
	}
	return slog.NewLogLogger(h.options.Logger.Handler(), slog.LevelWarn)
}

// fromThisMachine accepts loopback, and a connection to one of this machine's
// own addresses, which arrives from that same address.
func fromThisMachine(r *http.Request) bool {
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	if remote.Addr().Unmap().IsLoopback() {
		return true
	}
	address, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	local, err := netip.ParseAddrPort(address.String())
	return err == nil && local.Addr().Unmap() == remote.Addr().Unmap()
}

// parentHandler serves the API to muxplane. The connection was authenticated
// when op opened it, so these requests need no API token.
func (h *Handler) parentHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		finished := false
		// Deferred so an aborted request is logged too.
		defer func() { h.logParentRequest(r, recorder.status, started, finished) }()
		h.ServeHTTP(recorder, r.WithContext(context.WithValue(r.Context(), fromParentKey{}, true)))
		finished = true
	})
}

func (h *Handler) logParentRequest(r *http.Request, status int, started time.Time, finished bool) {
	machine := r.Header.Get(parent.CallerMachineHeader)
	// muxplane polls constantly on its own behalf; that is not worth a line.
	if h.options.Logger == nil || (machine == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead)) {
		return
	}
	if machine == "" {
		machine = "muxplane"
	}
	attributes := []any{"machine", clip(machine), "method", r.Method, "path", clip(r.URL.Path), "status", status, "duration", time.Since(started).Round(time.Millisecond)}
	if session := r.Header.Get(parent.CallerSessionHeader); session != "" {
		attributes = append(attributes, "session", clip(session))
	}
	if !finished {
		attributes = append(attributes, "aborted", true)
	}
	h.options.Logger.Info("request through muxplane", attributes...)
}

func clip(value string) string {
	if len(value) > 200 {
		return value[:200] + "…"
	}
	return value
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the connection to flush, hijack,
// and set deadlines.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// parentServer serves one channel of the parent connection.
func (s *Server) parentServer(name parent.Channel) *http.Server {
	server := &http.Server{
		Handler:           s.handler.parentHandler(),
		ReadHeaderTimeout: s.options.ReadHeaderTimeout,
		IdleTimeout:       s.options.IdleTimeout,
		ErrorLog:          s.handler.errorLog(),
	}
	if name == parent.Interactive {
		server.ReadTimeout, server.WriteTimeout = s.options.ReadTimeout, s.options.WriteTimeout
	}
	return server
}

// startParent connects out once the local listener is ready.
func (s *Server) startParent() {
	if s.options.Parent == nil {
		return
	}
	s.parentMu.Lock()
	defer s.parentMu.Unlock()
	if s.parentStopped || s.parentDone != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.parentCancel, s.parentDone = cancel, make(chan struct{})
	go func() {
		defer close(s.parentDone)
		s.options.Parent.Run(ctx, s.parentServer)
	}()
}

// stopParent begins disconnecting and returns a channel that closes when done.
func (s *Server) stopParent() <-chan struct{} {
	s.parentMu.Lock()
	defer s.parentMu.Unlock()
	s.parentStopped = true
	if s.parentDone == nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	s.parentCancel()
	return s.parentDone
}
