package pullrequest

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/domain"
)

// CheckState is a CI result normalized across forges.
type CheckState string

const (
	CheckPass      CheckState = "pass"
	CheckFail      CheckState = "fail"
	CheckPending   CheckState = "pending"
	CheckSkipped   CheckState = "skipped"
	CheckCancelled CheckState = "cancelled"
	// CheckNeutral passed with reservations, such as a Gitea warning.
	CheckNeutral CheckState = "neutral"
)

// Check is one CI check or commit status on a pull request's head commit.
type Check struct {
	Name        string
	Workflow    string
	Description string
	Link        string
	State       CheckState
	StartedAt   time.Time
	CompletedAt time.Time
	// HasJob reports that the check links to an Actions job on the
	// repository's own host, whose steps and log can be read.
	HasJob bool
	// RunID and JobID come from the job link. Gitea before 1.26 linked the
	// job's index within the run rather than its ID; the forge resolves it.
	// On Azure DevOps RunID is the build ID.
	RunID         int64
	JobID         int64
	resolvedJobID bool // Gitea run API supplied an ID rather than a status link's possible index.
	// Required checks must pass before the pull request can be merged. Only
	// forges that set PullRequest.RequiredChecks report it.
	Required bool
}

// Passed reports whether a check no longer stands in the way of a merge.
func (c Check) Passed() bool {
	return c.State == CheckPass || c.State == CheckNeutral || c.State == CheckSkipped
}

// Blocker describes a required check that has not passed.
func (c Check) Blocker() string {
	detail := "failed"
	switch c.State {
	case CheckPending:
		detail = "pending"
	case CheckCancelled:
		detail = "cancelled"
	}
	if c.Description != "" {
		detail += ": " + c.Description
	}
	return c.Name + " (" + detail + ")"
}

// Blocking returns the required checks that have not passed.
func Blocking(checks []Check) []Check {
	var blocking []Check
	for _, check := range checks {
		if check.Required && !check.Passed() {
			blocking = append(blocking, check)
		}
	}
	return blocking
}

// JobKey identifies a check's job for caching.
func (c Check) JobKey() string {
	return strconv.FormatInt(c.RunID, 10) + "/" + strconv.FormatInt(c.JobID, 10)
}

// Duration is how long a finished check ran, or 0 when unknown.
func (c Check) Duration() time.Duration {
	if c.StartedAt.IsZero() || c.CompletedAt.IsZero() || c.CompletedAt.Before(c.StartedAt) {
		return 0
	}
	return c.CompletedAt.Sub(c.StartedAt)
}

// Step is one step of a CI job.
type Step struct {
	Number      int
	Name        string
	State       CheckState
	StartedAt   time.Time
	CompletedAt time.Time
}

// Job is a CI job's steps and log text.
type Job struct {
	Name     string
	State    CheckState
	Steps    []Step
	Log      string
	LogError string
}

// Summarize counts checks the way the pull request list does: cancelled
// checks count as failed.
func Summarize(checks []Check) Checks {
	var summary Checks
	for _, check := range checks {
		switch check.State {
		case CheckFail, CheckCancelled:
			summary.Failed++
		case CheckPending:
			summary.Pending++
		default:
			summary.Passed++
		}
	}
	return summary
}

var checkOrder = map[CheckState]int{CheckFail: 0, CheckPending: 1, CheckCancelled: 2, CheckNeutral: 3, CheckPass: 4, CheckSkipped: 5}

// sortChecks puts failures first, then running checks, keeping name order.
func sortChecks(checks []Check) {
	slices.SortStableFunc(checks, func(a, b Check) int {
		if order := checkOrder[a.State] - checkOrder[b.State]; order != 0 {
			return order
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
}

// jobLink matches GitHub (/actions/runs/1/job/2) and Gitea
// (/actions/runs/1/jobs/2) job pages.
var jobLink = regexp.MustCompile(`/actions/runs/(\d+)/jobs?/(\d+)(?:[/?#]|$)`)

// withJobLink fills in a check's job from its link. Links to another host
// are left alone, so a status cannot make op read a job from elsewhere.
func withJobLink(check Check, host string) Check {
	parsed, err := url.Parse(check.Link)
	if err != nil || !strings.EqualFold(parsed.Hostname(), host) {
		return check
	}
	match := jobLink.FindStringSubmatch(parsed.Path)
	if match == nil {
		return check
	}
	run, runErr := strconv.ParseInt(match[1], 10, 64)
	job, jobErr := strconv.ParseInt(match[2], 10, 64)
	if runErr != nil || jobErr != nil {
		return check
	}
	check.HasJob, check.RunID, check.JobID = true, run, job
	return check
}

// actionsJob is the job shape shared by the GitHub and Gitea Actions APIs.
type actionsJob struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Steps      []struct {
		Number      int       `json:"number"`
		Name        string    `json:"name"`
		Status      string    `json:"status"`
		Conclusion  string    `json:"conclusion"`
		StartedAt   time.Time `json:"started_at"`
		CompletedAt time.Time `json:"completed_at"`
	} `json:"steps"`
}

func decodeActionsJob(output []byte) (Job, error) {
	var raw actionsJob
	if err := json.Unmarshal(output, &raw); err != nil {
		return Job{}, domain.NewError(domain.ErrorCodeInternal, "pullrequest.job", "decode job", err)
	}
	job := Job{Name: cleanLine(raw.Name), State: actionsState(raw.Status, raw.Conclusion)}
	for _, step := range raw.Steps {
		job.Steps = append(job.Steps, Step{
			Number:      step.Number,
			Name:        cleanLine(step.Name),
			State:       actionsState(step.Status, step.Conclusion),
			StartedAt:   step.StartedAt,
			CompletedAt: step.CompletedAt,
		})
	}
	return job, nil
}

func actionsState(status, conclusion string) CheckState {
	if status != "" && status != "completed" {
		return CheckPending
	}
	switch conclusion {
	case "success":
		return CheckPass
	case "skipped":
		return CheckSkipped
	case "cancelled":
		return CheckCancelled
	case "neutral":
		return CheckNeutral
	case "":
		return CheckPending
	default:
		return CheckFail
	}
}

// cleanLog strips terminal escape sequences, which Actions logs use for
// colors, and any remaining control characters. A progress display redraws
// its line after carriage returns, so only the last redraw is kept.
func cleanLog(log []byte) string {
	lines := strings.Split(ansi.Strip(string(log)), "\n")
	for index, line := range lines {
		line = strings.TrimRight(line, "\r")
		if last := strings.LastIndex(line, "\r"); last >= 0 {
			line = line[last+1:]
		}
		lines[index] = line
	}
	return clean(strings.Join(lines, "\n"))
}
