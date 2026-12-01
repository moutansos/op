package git

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/moutansos/op/internal/domain"
)

type cloneProgressWriter struct {
	report      func(domain.CloneProgress)
	pending     bytes.Buffer
	diagnostics bytes.Buffer
	last        domain.CloneProgress
}

func (w *cloneProgressWriter) Write(data []byte) (int, error) {
	size := len(data)
	// Git replaces in-flight progress with carriage returns; diagnostics and
	// completed stages normally end in newlines. Either may span writes.
	for len(data) > 0 {
		end := bytes.IndexAny(data, "\r\n")
		if end < 0 {
			w.pending.Write(data)
			break
		}
		w.pending.Write(data[:end])
		w.flush()
		data = data[end+1:]
	}
	return size, nil
}

func (w *cloneProgressWriter) flush() {
	line := w.pending.String()
	w.pending.Reset()
	if line == "" {
		return
	}
	if progress, ok := parseCloneProgress(line); ok {
		if progress != w.last {
			w.last = progress
			w.report(progress)
		}
		return
	}
	w.diagnostics.WriteString(line)
	w.diagnostics.WriteByte('\n')
}

func parseCloneProgress(line string) (domain.CloneProgress, bool) {
	stage, detail, found := strings.Cut(strings.TrimPrefix(line, "remote: "), ":")
	if !found {
		return domain.CloneProgress{}, false
	}
	switch stage {
	case "Enumerating objects", "Counting objects", "Compressing objects", "Receiving objects",
		"Resolving deltas", "Updating files", "Filtering content", "Checking out files":
	default:
		return domain.CloneProgress{}, false
	}
	progress := domain.CloneProgress{Stage: stage, Percent: -1}
	if number, _, found := strings.Cut(strings.TrimSpace(detail), "%"); found {
		if percent, err := strconv.Atoi(number); err == nil && percent >= 0 && percent <= 100 {
			progress.Percent = percent
		}
	}
	return progress, true
}
