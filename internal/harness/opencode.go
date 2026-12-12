package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/moutansos/op/internal/domain"
)

type openCodeModel struct {
	ProviderID string `json:"providerID"`
	ID         string `json:"id"`
	Variant    string `json:"variant,omitempty"`
}

// parseOpenCodeModel reads provider/model with an optional #variant.
func parseOpenCodeModel(model string) (openCodeModel, error) {
	provider, rest, ok := strings.Cut(model, "/")
	id, variant, _ := strings.Cut(rest, "#")
	if !ok || provider == "" || id == "" {
		return openCodeModel{}, invalid("model", "an OpenCode model is provider/model, with an optional #variant")
	}
	return openCodeModel{ProviderID: provider, ID: id, Variant: variant}, nil
}

var openCodeSessionPattern = regexp.MustCompile(`^ses_[A-Za-z0-9]{8,64}$`)

// maxArgBytes keeps a request body under Linux's limit for one argument.
const maxArgBytes = 120 << 10

// openCode talks to OpenCode's background service through `opencode api`,
// which finds the service and its password the same way the TUI does.
type openCode struct {
	runner Runner
	bin    string
	path   string
}

func (o openCode) api(ctx context.Context, method, path string, body any) (string, error) {
	args := []string{"api", method, path}
	if body != nil {
		data, err := marshalNoEscape(body)
		if err != nil {
			return "", err
		}
		if len(data) > maxArgBytes {
			return "", invalid("prompt", fmt.Sprintf("is too large to send to OpenCode once encoded (%d bytes, limit %d)", len(data), maxArgBytes))
		}
		args = append(args, "--data", string(data))
	}
	result, err := o.runner.Run(ctx, Command{Path: o.bin, Args: args, Env: []string{"PATH=" + o.path}})
	if err != nil {
		return result.Stdout, err
	}
	return result.Stdout, nil
}

func marshalNoEscape(value any) ([]byte, error) {
	var b strings.Builder
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSpace(b.String())), nil
}

func (o openCode) createSession(ctx context.Context, title string, metadata map[string]string, dir, model string) (string, error) {
	request := map[string]any{"title": title, "location": map[string]string{"directory": dir}, "metadata": metadata}
	if model != "" {
		parsed, err := parseOpenCodeModel(model)
		if err != nil {
			return "", err
		}
		request["model"] = parsed
	}
	out, err := o.api(ctx, "post", "/api/session", request)
	if err != nil {
		return "", fmt.Errorf("create the OpenCode session: %w", err)
	}
	var response struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &response); err != nil || !openCodeSessionPattern.MatchString(response.Data.ID) {
		return "", fmt.Errorf("create the OpenCode session: OpenCode did not return a session id")
	}
	return response.Data.ID, nil
}

// hide archives the session so it stays out of session lists, and turns
// its push bell off so no phone is notified. An OpenCode without push
// notifications has no bell, which is fine.
func (o openCode) hide(ctx context.Context, sessionID string) error {
	path := "/api/session/" + url.PathEscape(sessionID)
	if _, err := o.api(ctx, "patch", path, map[string]bool{"archived": true}); err != nil {
		return fmt.Errorf("archive the OpenCode session: %w", err)
	}
	if _, err := o.api(ctx, "put", "/api/experimental/push/session/"+url.PathEscape(sessionID), map[string]string{"level": "none"}); err != nil && !strings.Contains(err.Error(), "HTTP 404") {
		return fmt.Errorf("silence the OpenCode session bell: %w", err)
	}
	return nil
}

func (o openCode) prompt(ctx context.Context, sessionID, text string) error {
	if _, err := o.api(ctx, "post", "/api/session/"+url.PathEscape(sessionID)+"/prompt", map[string]string{"text": text}); err != nil {
		return fmt.Errorf("send the prompt to OpenCode: %w", err)
	}
	return nil
}

type openCodeState struct {
	Running    bool
	Permission string
	Question   string
}

func (o openCode) state(ctx context.Context, sessionID string) (openCodeState, error) {
	path := "/api/session/" + url.PathEscape(sessionID)
	activeOut, err := o.api(ctx, "get", "/api/session/active", nil)
	if err != nil {
		return openCodeState{}, err
	}
	permissionOut, err := o.api(ctx, "get", path+"/permission", nil)
	if err != nil {
		return openCodeState{}, err
	}
	formOut, err := o.api(ctx, "get", path+"/form", nil)
	if err != nil {
		return openCodeState{}, err
	}
	var active struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(activeOut)), &active); err != nil {
		return openCodeState{}, fmt.Errorf("OpenCode active sessions were not JSON")
	}
	var permissions struct {
		Data []struct {
			Action    string   `json:"action"`
			Resources []string `json:"resources"`
			Message   string   `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(permissionOut)), &permissions); err != nil {
		return openCodeState{}, fmt.Errorf("OpenCode permissions were not JSON")
	}
	var forms struct {
		Data []struct {
			Title string `json:"title"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(formOut)), &forms); err != nil {
		return openCodeState{}, fmt.Errorf("OpenCode forms were not JSON")
	}
	state := openCodeState{}
	_, state.Running = active.Data[sessionID]
	if len(permissions.Data) > 0 {
		request := permissions.Data[0]
		state.Permission = request.Message
		if state.Permission == "" {
			state.Permission = strings.TrimSpace(request.Action + " " + strings.Join(request.Resources, ", "))
		}
	}
	if len(forms.Data) > 0 {
		state.Question = forms.Data[0].Title
	}
	return state, nil
}

// messages returns the session's latest messages, newest first, as OpenCode
// sends them.
//
// Messages carry tool output, so a page that is too large to read is asked
// for again with fewer messages.
func (o openCode) messages(ctx context.Context, sessionID string, limit int) (json.RawMessage, error) {
	var out string
	var err error
	for _, size := range []int{limit, min(limit, 25), min(limit, 5)} {
		out, err = o.api(ctx, "get", "/api/session/"+url.PathEscape(sessionID)+"/message?limit="+strconv.Itoa(size)+"&order=desc", nil)
		if err == nil || !strings.Contains(err.Error(), "output is over") {
			break
		}
	}
	if err != nil {
		return nil, domain.NewError(domain.ErrorCodeDependency, "harness.output", "read the OpenCode session", err)
	}
	var response struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &response); err != nil || len(response.Data) == 0 {
		return nil, domain.NewError(domain.ErrorCodeDependency, "harness.output", "OpenCode messages were not JSON", err)
	}
	return response.Data, nil
}

func (o openCode) interrupt(ctx context.Context, sessionID string) error {
	_, err := o.api(ctx, "post", "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil)
	return err
}

func (o openCode) delete(ctx context.Context, sessionID string) error {
	_, err := o.api(ctx, "delete", "/api/session/"+url.PathEscape(sessionID), nil)
	return err
}
