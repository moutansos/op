package pullrequest

import (
	"encoding/json"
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
	// JobID identifies the Actions job behind the check, or is 0 for an
	// external status whose log cannot be read.
	JobID int64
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

// Summarize counts checks the way the pull request list does.
func Summarize(checks []Check) Checks {
	var summary Checks
	for _, check := range checks {
		switch check.State {
		case CheckFail:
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
var jobLink = regexp.MustCompile(`/actions/runs/\d+/jobs?/(\d+)(?:[/?#]|$)`)

func jobIDFromLink(link string) int64 {
	match := jobLink.FindStringSubmatch(link)
	if match == nil {
		return 0
	}
	id, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0
	}
	return id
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
	job := Job{Name: clean(raw.Name), State: actionsState(raw.Status, raw.Conclusion)}
	for _, step := range raw.Steps {
		job.Steps = append(job.Steps, Step{
			Number:      step.Number,
			Name:        clean(step.Name),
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
// colors, and any remaining control characters.
func cleanLog(log []byte) string {
	return clean(ansi.Strip(string(log)))
}
