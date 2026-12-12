package server

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/harness"
)

// HarnessService lists the coding-agent harnesses on this machine and runs
// them. internal/harness implements it.
type HarnessService interface {
	Harnesses(context.Context, bool) harness.Inventory
	Start(context.Context, harness.StartRequest, string) (harness.Run, bool, error)
	List() []harness.Run
	Get(context.Context, string) (harness.Run, error)
	Output(context.Context, string, int) (harness.Output, error)
	Stop(context.Context, string, *bool) (harness.Run, error)
}

// A prompt may be 64 KiB, which is more than the default body limit.
const maxRunBodyBytes = 256 << 10

const stopTimeout = 2 * time.Minute

// RunsResponse is returned by GET /v1/runs.
type RunsResponse struct {
	Runs []harness.Run `json:"runs"`
}

func (h *Handler) harnessRoutes() {
	h.mux.Handle("GET /v1/harnesses", h.authenticate(h.withHarness(h.listHarnesses)))
	h.mux.Handle("GET /v1/runs", h.authenticate(h.withHarness(h.listRuns)))
	h.mux.Handle("POST /v1/runs", h.authenticate(h.withHarness(h.startRun)))
	h.mux.Handle("GET /v1/runs/{id}", h.authenticate(h.withHarness(h.getRun)))
	h.mux.Handle("DELETE /v1/runs/{id}", h.authenticate(h.withHarness(h.stopRun)))
	h.mux.Handle("GET /v1/runs/{id}/output", h.authenticate(h.withHarness(h.runOutput)))
	h.mux.HandleFunc("/v1/harnesses", methodNotAllowed(http.MethodGet))
	h.mux.HandleFunc("/v1/runs", methodNotAllowed(http.MethodGet, http.MethodPost))
	h.mux.HandleFunc("/v1/runs/{id}", methodNotAllowed(http.MethodGet, http.MethodDelete))
	h.mux.HandleFunc("/v1/runs/{id}/output", methodNotAllowed(http.MethodGet))
}

func (h *Handler) withHarness(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.options.Harness == nil {
			writeError(w, domain.NewError(domain.ErrorCodeDependency, "server.harness", "harness runs are not configured on this server", nil))
			return
		}
		next(w, r)
	}
}

func queryBool(w http.ResponseWriter, r *http.Request, name string) (*bool, bool) {
	value := r.URL.Query().Get(name)
	if value == "" {
		return nil, true
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		writeError(w, domain.FieldError(domain.ErrorCodeInvalidArgument, "server.request", name, "must be true or false"))
		return nil, false
	}
	return &parsed, true
}

func (h *Handler) listHarnesses(w http.ResponseWriter, r *http.Request) {
	refresh, ok := queryBool(w, r, "refresh")
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, h.options.Harness.Harnesses(r.Context(), refresh != nil && *refresh))
}

func (h *Handler) listRuns(w http.ResponseWriter, _ *http.Request) {
	runs := h.options.Harness.List()
	if runs == nil {
		runs = []harness.Run{}
	}
	writeJSON(w, http.StatusOK, RunsResponse{Runs: runs})
}

func (h *Handler) startRun(w http.ResponseWriter, r *http.Request) {
	var request harness.StartRequest
	if !h.decodeJSONLimit(w, r, &request, maxRunBodyBytes) {
		return
	}
	key, ok := idempotencyKey(w, r)
	if !ok {
		return
	}
	run, replayed, err := h.options.Harness.Start(r.Context(), request, key)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/runs/"+url.PathEscape(run.ID))
	if replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	// A replay answers like the first request, as replayed jobs do.
	writeJSON(w, http.StatusAccepted, run)
}

func pathRunID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !harness.ValidID(id) {
		writeError(w, domain.ResourceError(domain.ErrorCodeNotFound, "server.request", "run", "run not found", nil))
		return "", false
	}
	return id, true
}

func (h *Handler) getRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathRunID(w, r)
	if !ok {
		return
	}
	run, err := h.options.Harness.Get(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (h *Handler) stopRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathRunID(w, r)
	if !ok {
		return
	}
	keep, ok := queryBool(w, r, "keep")
	if !ok {
		return
	}
	// A stop that has begun finishes even if the caller goes away, so a
	// window is never left half closed, but it cannot hang forever.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), stopTimeout)
	defer cancel()
	run, err := h.options.Harness.Stop(ctx, id, keep)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (h *Handler) runOutput(w http.ResponseWriter, r *http.Request) {
	id, ok := pathRunID(w, r)
	if !ok {
		return
	}
	limit := 0
	if value := r.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			writeError(w, domain.FieldError(domain.ErrorCodeInvalidArgument, "server.request", "limit", "must be a non-negative number"))
			return
		}
		limit = parsed
	}
	output, err := h.options.Harness.Output(r.Context(), id, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, output)
}
