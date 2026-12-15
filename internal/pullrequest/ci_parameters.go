package pullrequest

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"

	"go.yaml.in/yaml/v3"
)

// CIParameter describes one manual input in declaration order. Options and
// defaults retain their original spelling (e.g. the release version "1.00").
type CIParameter struct {
	Name, Label, Description string
	Type                     string
	Required                 bool
	Options                  []string
	Default                  string
	HasDefault               bool
}

func (c *Client) Parameters(ctx context.Context, w Workspace, workflow Workflow, ref string) ([]CIParameter, error) {
	if !validWorkflowID(w.Forge, workflow.ID) || strings.TrimSpace(ref) == "" {
		return nil, errors.New("select a workflow and enter a branch or tag")
	}
	f, err := c.forge(ctx, w)
	if err != nil {
		return nil, err
	}
	return f.parameters(ctx, w, workflow, strings.TrimSpace(ref))
}

func shortRef(ref string) string {
	if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return branch
	}
	return strings.TrimPrefix(ref, "refs/tags/")
}

func (g githubForge) parameters(ctx context.Context, w Workspace, workflow Workflow, ref string) ([]CIParameter, error) {
	endpoint := "repos/" + w.Repo + "/contents/.github/workflows/" + url.PathEscape(workflow.ID) + "?ref=" + url.QueryEscape(shortRef(ref))
	data, err := g.gh(ctx, w, "api", "--hostname", w.Host, "-H", "Accept: application/vnd.github.raw+json", endpoint)
	if err != nil {
		return nil, commandError(ctx, "ci.parameters", workflow.ID, "read workflow", err)
	}
	params, err := actionsParameters(data)
	if err != nil {
		return nil, err
	}
	// Environment options are repository data rather than YAML literals. If
	// the token cannot list them, the field still accepts an environment name.
	var environments []string
	for i := range params {
		if params[i].Type != "environment" || len(params[i].Options) > 0 {
			continue
		}
		if environments == nil {
			environments = []string{}
			names, err := g.gh(ctx, w, "api", "--hostname", w.Host, "--paginate", "--jq", ".environments[].name", "repos/"+w.Repo+"/environments?per_page=100")
			if err == nil {
				for _, name := range strings.Split(string(names), "\n") {
					if name != "" && name == cleanLine(name) {
						environments = append(environments, name)
					}
				}
			}
		}
		params[i].Options = environments
	}
	return params, nil
}

func (g giteaForge) parameters(ctx context.Context, w Workspace, workflow Workflow, ref string) ([]CIParameter, error) {
	path := workflow.Path
	if path == "" {
		path = ".gitea/workflows/" + workflow.ID
	}
	if !fs.ValidPath(path) || !strings.HasSuffix(path, "/"+workflow.ID) {
		return nil, errors.New("invalid Gitea workflow path")
	}
	// Gitea's raw-file endpoint prefers branches over tags and can fall
	// back to the default branch for an unknown ref. Resolve it first.
	sha, err := g.refCommit(ctx, w, ref)
	if err != nil {
		return nil, err
	}
	endpoint := g.repoPath(w, "/raw/"+(&url.URL{Path: path}).EscapedPath()+"?ref="+sha)
	data, err := g.request(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, g.fail(ctx, "ci.parameters", workflow.ID, "read workflow", err)
	}
	return actionsParameters(data)
}

func (g giteaForge) refCommit(ctx context.Context, w Workspace, ref string) (string, error) {
	name := shortRef(ref)
	if !fs.ValidPath(name) || name == "." || strings.Contains(name, `\`) {
		return "", errors.New("invalid branch or tag")
	}
	collection := "/branches/"
	if strings.HasPrefix(ref, "refs/tags/") {
		collection = "/tags/"
	}
	data, err := g.request(ctx, http.MethodGet, g.repoPath(w, collection+(&url.URL{Path: name}).EscapedPath()), nil)
	if err != nil {
		return "", g.fail(ctx, "ci.parameters", w.Repo, "resolve branch or tag", err)
	}
	var result struct {
		Name   string
		Commit struct{ ID, SHA string }
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	sha := result.Commit.ID
	if collection == "/tags/" {
		sha = result.Commit.SHA
	}
	if _, err := hex.DecodeString(sha); err != nil || (len(sha) != 40 && len(sha) != 64) || result.Name != name {
		return "", errors.New("Gitea did not resolve the requested branch or tag")
	}
	return sha, nil
}

func (a azureForge) parameters(ctx context.Context, w Workspace, workflow Workflow, ref string) ([]CIParameter, error) {
	var pipeline struct{ Configuration struct{ Path string } }
	endpoint := a.projectURL(w, "/_apis/pipelines/"+workflow.ID+"?"+azureAPIVersion)
	if err := a.get(ctx, endpoint, &pipeline); err != nil {
		return nil, apiFailure(ctx, "ci.parameters", workflow.ID, "read pipeline", err)
	}
	if pipeline.Configuration.Path == "" {
		return nil, errors.New("this pipeline has no YAML definition")
	}
	kind := "branch"
	if strings.HasPrefix(ref, "refs/tags/") {
		kind = "tag"
	}
	query := url.Values{
		"path":                          {pipeline.Configuration.Path},
		"versionDescriptor.versionType": {kind},
		"versionDescriptor.version":     {shortRef(ref)},
	}
	data, err := a.request(ctx, http.MethodGet, a.repoURL(w, "/items?"+query.Encode()+"&"+azureAPIVersion), "application/octet-stream", nil)
	if err != nil {
		return nil, apiFailure(ctx, "ci.parameters", workflow.ID, "read pipeline YAML", err)
	}
	var doc struct{ Parameters []yamlParameter }
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("read pipeline parameters: %w", err)
	}
	return parameterList(doc.Parameters, true)
}

type yamlParameter struct {
	Name, Description, Type string
	Label                   string `yaml:"displayName"`
	Required                bool
	Options, Values         []string
	Default                 yaml.Node
}

func actionsParameters(data []byte) ([]CIParameter, error) {
	// Read the trigger as a node: `on` can be a scalar, list or mapping,
	// and decoding inputs as a Go map would lose the author's field order.
	var doc struct {
		On yaml.Node `yaml:"on"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("read workflow triggers: %w", err)
	}
	on := doc.On
	const dispatch = "workflow_dispatch"
	switch on.Kind {
	case yaml.ScalarNode:
		if on.Value == dispatch {
			return nil, nil
		}
	case yaml.SequenceNode:
		for _, event := range on.Content {
			if event.Value == dispatch {
				return nil, nil
			}
		}
	case yaml.MappingNode:
		for i := 0; i < len(on.Content); i += 2 {
			if on.Content[i].Value != dispatch {
				continue
			}
			var trigger struct{ Inputs yaml.Node }
			if err := on.Content[i+1].Decode(&trigger); err != nil {
				return nil, err
			}
			inputs := trigger.Inputs
			if inputs.Kind == yaml.AliasNode {
				inputs = *inputs.Alias
			}
			if inputs.Kind != 0 && inputs.Kind != yaml.MappingNode && inputs.ShortTag() != "!!null" {
				return nil, errors.New("expected a mapping of workflow inputs")
			}
			var fields []yamlParameter
			for j := 0; j < len(inputs.Content); j += 2 {
				var field yamlParameter
				if err := inputs.Content[j+1].Decode(&field); err != nil {
					return nil, err
				}
				field.Name = inputs.Content[j].Value
				fields = append(fields, field)
			}
			return parameterList(fields, false)
		}
	}
	return nil, errors.New("this workflow does not define workflow_dispatch at this ref")
}

func parameterList(fields []yamlParameter, azure bool) ([]CIParameter, error) {
	seen := make(map[string]bool)
	var params []CIParameter
	for _, field := range fields {
		if field.Name == "" || cleanLine(field.Name) != field.Name || seen[field.Name] {
			return nil, errors.New("invalid or duplicate parameter name")
		}
		seen[field.Name] = true
		p := CIParameter{Name: field.Name, Label: cleanLine(field.Label), Description: cleanLine(field.Description),
			Type: cleanLine(field.Type), Required: field.Required, Options: field.Options}
		if p.Type == "" {
			p.Type = "string"
		}
		if azure {
			p.Options = field.Values
			p.Required = field.Default.Kind == 0
		}
		if p.Type == "boolean" {
			if len(p.Options) == 0 {
				p.Options = []string{"false", "true"}
			}
			for i, option := range p.Options {
				p.Options[i] = strings.ToLower(option)
			}
		}
		for _, option := range p.Options {
			if clean(option) != option || strings.ContainsAny(option, "\r\n\t") {
				return nil, fmt.Errorf("invalid option for %s", p.Name)
			}
		}
		if field.Default.Kind != 0 {
			p.HasDefault = true
			if field.Default.Kind == yaml.ScalarNode {
				p.Default = field.Default.Value
				if p.Type == "boolean" {
					p.Default = strings.ToLower(p.Default)
				}
			} else {
				var value any
				if err := field.Default.Decode(&value); err != nil {
					return nil, err
				}
				data, err := json.Marshal(value)
				if err != nil {
					return nil, err
				}
				p.Default = string(data)
			}
			if clean(p.Default) != p.Default {
				return nil, fmt.Errorf("invalid default for %s", p.Name)
			}
		}
		params = append(params, p)
	}
	return params, nil
}
