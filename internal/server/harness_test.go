package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/harness"
)

type fakeHarness struct {
	started harness.StartRequest
	key     string
	keep    *bool
	limit   int
	refresh bool
}

const fakeRunID = "run_aaaaaaaaaaaaaaaa"

func (f *fakeHarness) Harnesses(_ context.Context, refresh bool) harness.Inventory {
	f.refresh = refresh
	return harness.Inventory{Harnesses: []harness.Tool{{Name: "claude", Installed: true, Launchable: true, Via: harness.ViaTmux}}, Runs: harness.RunsInfo{Enabled: true, MaxActive: 8}}
}

func (f *fakeHarness) Start(_ context.Context, request harness.StartRequest, key string) (harness.Run, bool, error) {
	f.started, f.key = request, key
	if request.Harness == "vim" {
		return harness.Run{}, false, domain.FieldError(domain.ErrorCodeInvalidArgument, "harness.validate", "harness", "must be one of opencode, claude, codex")
	}
	if request.Harness == "codex" {
		return harness.Run{}, false, domain.NewError(domain.ErrorCodeForbidden, "harness.start", "runs are off on this machine", nil)
	}
	return harness.Run{ID: fakeRunID, Status: harness.StatusStarting, Harness: request.Harness}, key == "replay", nil
}

func (f *fakeHarness) List() []harness.Run {
	return []harness.Run{{ID: fakeRunID, Status: harness.StatusRunning}}
}

func (f *fakeHarness) Get(_ context.Context, id string) (harness.Run, error) {
	if id != fakeRunID {
		return harness.Run{}, domain.ResourceError(domain.ErrorCodeNotFound, "harness.get", "run", "run not found", nil)
	}
	return harness.Run{ID: id, Status: harness.StatusBlocked, Detail: "approval: Do you want to proceed?"}, nil
}

func (f *fakeHarness) Output(_ context.Context, id string, limit int) (harness.Output, error) {
	f.limit = limit
	return harness.Output{ID: id, Kind: "pane", Text: "screen"}, nil
}

func (f *fakeHarness) Stop(_ context.Context, id string, keep *bool) (harness.Run, error) {
	f.keep = keep
	return harness.Run{ID: id, Status: harness.StatusStopped}, nil
}

func TestHarnessRoutes(t *testing.T) {
	runs := &fakeHarness{}
	handler := newTestHandler(t, &fakeService{}, func(options *Options) { options.Harness = runs })

	if got := request(handler, http.MethodGet, "/v1/harnesses", "", "", ""); got.Code != http.StatusUnauthorized {
		t.Errorf("harnesses without a token: %d", got.Code)
	}
	listed := request(handler, http.MethodGet, "/v1/harnesses?refresh=true", "", testToken, "")
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"launchable":true`) || !runs.refresh {
		t.Errorf("harnesses: %d %s", listed.Code, listed.Body)
	}
	if got := request(handler, http.MethodGet, "/v1/harnesses?refresh=maybe", "", testToken, ""); got.Code != http.StatusBadRequest {
		t.Errorf("bad refresh: %d", got.Code)
	}

	started := requestWithIdempotency(handler, http.MethodPost, "/v1/runs", `{"harness":"claude","prompt":"Review it","project":{"ephemeral":true,"repo":"https://h/r","ref":"main"}}`, testToken, "application/json", "key-1")
	if started.Code != http.StatusAccepted || started.Header().Get("Location") != "/v1/runs/"+fakeRunID {
		t.Fatalf("start: %d %v %s", started.Code, started.Header(), started.Body)
	}
	if runs.started.Project == nil || runs.started.Project.Repo != "https://h/r" || runs.key != "key-1" {
		t.Errorf("start request: %+v %q", runs.started, runs.key)
	}
	replay := requestWithIdempotency(handler, http.MethodPost, "/v1/runs", `{"harness":"claude","prompt":"x"}`, testToken, "application/json", "replay")
	if replay.Code != http.StatusAccepted || replay.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("replay: %d %v", replay.Code, replay.Header())
	}
	if got := request(handler, http.MethodPost, "/v1/runs", `{"harness":"claude","prompt":"x","typo":1}`, testToken, "application/json"); got.Code != http.StatusBadRequest {
		t.Errorf("unknown field: %d", got.Code)
	}
	if got := request(handler, http.MethodPost, "/v1/runs", `{"harness":"vim","prompt":"x"}`, testToken, "application/json"); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), `"field":"harness"`) {
		t.Errorf("invalid harness: %d %s", got.Code, got.Body)
	}
	if got := request(handler, http.MethodPost, "/v1/runs", `{"harness":"codex","prompt":"x"}`, testToken, "application/json"); got.Code != http.StatusForbidden {
		t.Errorf("runs off: %d", got.Code)
	}
	big := `{"harness":"claude","prompt":"` + strings.Repeat("a", 100<<10) + `"}`
	if got := request(handler, http.MethodPost, "/v1/runs", big, testToken, "application/json"); got.Code != http.StatusAccepted {
		t.Errorf("a 100 KiB body is within the run limit: %d %s", got.Code, got.Body)
	}
	huge := `{"harness":"claude","prompt":"` + strings.Repeat("a", 300<<10) + `"}`
	if got := request(handler, http.MethodPost, "/v1/runs", huge, testToken, "application/json"); got.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversized body: %d", got.Code)
	}

	if got := request(handler, http.MethodGet, "/v1/runs", "", testToken, ""); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"runs":[`) {
		t.Errorf("list: %d %s", got.Code, got.Body)
	}
	if got := request(handler, http.MethodGet, "/v1/runs/"+fakeRunID, "", testToken, ""); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"status":"blocked"`) {
		t.Errorf("get: %d %s", got.Code, got.Body)
	}
	if got := request(handler, http.MethodGet, "/v1/runs/run_bbbbbbbbbbbbbbbb", "", testToken, ""); got.Code != http.StatusNotFound {
		t.Errorf("missing run: %d", got.Code)
	}
	if got := request(handler, http.MethodGet, "/v1/runs/../etc", "", testToken, ""); got.Code == http.StatusOK {
		t.Errorf("a malformed id must not reach the service: %d", got.Code)
	}
	if got := request(handler, http.MethodGet, "/v1/runs/"+fakeRunID+"/output?limit=40", "", testToken, ""); got.Code != http.StatusOK || runs.limit != 40 {
		t.Errorf("output: %d %d", got.Code, runs.limit)
	}
	if got := request(handler, http.MethodGet, "/v1/runs/"+fakeRunID+"/output?limit=-1", "", testToken, ""); got.Code != http.StatusBadRequest {
		t.Errorf("bad limit: %d", got.Code)
	}
	if got := request(handler, http.MethodDelete, "/v1/runs/"+fakeRunID+"?keep=true", "", testToken, ""); got.Code != http.StatusOK || runs.keep == nil || !*runs.keep {
		t.Errorf("stop: %d %v", got.Code, runs.keep)
	}
	if got := request(handler, http.MethodPut, "/v1/runs/"+fakeRunID, "", testToken, ""); got.Code != http.StatusMethodNotAllowed {
		t.Errorf("put: %d", got.Code)
	}
}

func TestHarnessRoutesWithoutAService(t *testing.T) {
	handler := newTestHandler(t, &fakeService{}, nil)
	for _, path := range []string{"/v1/harnesses", "/v1/runs"} {
		if got := request(handler, http.MethodGet, path, "", testToken, ""); got.Code != http.StatusServiceUnavailable {
			t.Errorf("%s without a harness service: %d", path, got.Code)
		}
	}
}
