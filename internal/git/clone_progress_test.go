package git

import (
	"slices"
	"testing"

	"github.com/moutansos/op/internal/domain"
)

func TestCloneProgressWriterStreamsStagesAndKeepsDiagnostics(t *testing.T) {
	var updates []domain.CloneProgress
	writer := cloneProgressWriter{report: func(progress domain.CloneProgress) {
		updates = append(updates, progress)
	}}
	_, _ = writer.Write([]byte("remote: Enumerating objects: 100, done.\r\nremote: Count"))
	_, _ = writer.Write([]byte("ing objects:  25% (25/100)\rremote: Counting objects:  25% (25/100)\rReceiving objects:  50% (50/100)\r"))
	want := []domain.CloneProgress{
		{Stage: "Enumerating objects", Percent: -1},
		{Stage: "Counting objects", Percent: 25},
		{Stage: "Receiving objects", Percent: 50},
	}
	if !slices.Equal(updates, want) {
		t.Fatalf("live progress = %#v, want %#v", updates, want)
	}
	_, _ = writer.Write([]byte("remote: a diagnostic\r\nfatal: clone interrupted"))
	writer.flush()
	if got, want := writer.diagnostics.String(), "remote: a diagnostic\nfatal: clone interrupted\n"; got != want {
		t.Fatalf("diagnostics = %q, want %q", got, want)
	}
}
