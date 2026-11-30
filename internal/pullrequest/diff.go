package pullrequest

import (
	"strconv"
	"strings"
)

// DiffLineKind classifies one rendered line of a file's diff.
type DiffLineKind int

const (
	DiffContext DiffLineKind = iota
	DiffAdded
	DiffRemoved
	// DiffHunk is an @@ header; Text holds the section heading after it.
	DiffHunk
	// DiffNote is a line such as "\ No newline at end of file".
	DiffNote
)

type DiffLine struct {
	Kind DiffLineKind
	// Old and New are line numbers, or 0 where the line does not exist.
	Old  int
	New  int
	Text string
}

type DiffFileStatus string

const (
	DiffModified DiffFileStatus = "modified"
	DiffCreated  DiffFileStatus = "added"
	DiffDeleted  DiffFileStatus = "deleted"
	DiffRenamed  DiffFileStatus = "renamed"
)

type DiffFile struct {
	Path      string
	OldPath   string
	Status    DiffFileStatus
	Binary    bool
	Additions int
	Deletions int
	Lines     []DiffLine
}

// ParseDiff splits a unified git diff into files with numbered lines.
func ParseDiff(raw []byte) []DiffFile {
	var files []DiffFile
	var file *DiffFile
	oldLine, newLine := 0, 0
	// oldLeft and newLeft count the hunk's remaining lines, so the hunk ends
	// exactly where its header says and a context line whose leading space
	// was stripped is still context.
	oldLeft, newLeft := 0, 0
	inHunk := false
	for _, line := range strings.Split(clean(string(raw)), "\n") {
		if rest, found := strings.CutPrefix(line, "diff --git "); found {
			files = append(files, DiffFile{Status: DiffModified})
			file = &files[len(files)-1]
			file.OldPath, file.Path = splitGitPaths(rest)
			inHunk = false
			continue
		}
		if file == nil {
			continue
		}
		if strings.HasPrefix(line, "@@") {
			oldLine, oldLeft, newLine, newLeft = parseHunk(line)
			heading := ""
			if end := strings.Index(line[2:], "@@"); end >= 0 {
				heading = strings.TrimSpace(line[end+4:])
			}
			file.Lines = append(file.Lines, DiffLine{Kind: DiffHunk, Text: heading})
			inHunk = true
			continue
		}
		if !inHunk {
			switch {
			case strings.HasPrefix(line, "new file mode"):
				file.Status = DiffCreated
			case strings.HasPrefix(line, "deleted file mode"):
				file.Status = DiffDeleted
			case strings.HasPrefix(line, "rename from "):
				file.Status, file.OldPath = DiffRenamed, unquotePath(strings.TrimPrefix(line, "rename from "))
			case strings.HasPrefix(line, "rename to "):
				file.Status, file.Path = DiffRenamed, unquotePath(strings.TrimPrefix(line, "rename to "))
			case strings.HasPrefix(line, "--- "):
				if path := diffPath(strings.TrimPrefix(line, "--- ")); path != "" {
					file.OldPath = path
				}
			case strings.HasPrefix(line, "+++ "):
				if path := diffPath(strings.TrimPrefix(line, "+++ ")); path != "" {
					file.Path = path
				}
			case strings.HasPrefix(line, "Binary files "), strings.HasPrefix(line, "GIT binary patch"):
				file.Binary = true
				file.Lines = append(file.Lines, DiffLine{Kind: DiffNote, Text: "Binary file not shown."})
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, `\`):
			file.Lines = append(file.Lines, DiffLine{Kind: DiffNote, Text: strings.TrimSpace(line[1:])})
		case oldLeft <= 0 && newLeft <= 0:
			// Past the hunk's last line: nothing until the next hunk or file.
		case strings.HasPrefix(line, "+"):
			file.Lines = append(file.Lines, DiffLine{Kind: DiffAdded, New: newLine, Text: line[1:]})
			file.Additions++
			newLine++
			newLeft--
		case strings.HasPrefix(line, "-"):
			file.Lines = append(file.Lines, DiffLine{Kind: DiffRemoved, Old: oldLine, Text: line[1:]})
			file.Deletions++
			oldLine++
			oldLeft--
		case strings.HasPrefix(line, " "), line == "":
			text := ""
			if line != "" {
				text = line[1:]
			}
			file.Lines = append(file.Lines, DiffLine{Kind: DiffContext, Old: oldLine, New: newLine, Text: text})
			oldLine++
			newLine++
			oldLeft--
			newLeft--
		}
	}
	for index := range files {
		if files[index].Path == "" {
			files[index].Path = files[index].OldPath
		}
		if files[index].Status == DiffRenamed && files[index].OldPath == files[index].Path {
			files[index].Status = DiffModified
		}
	}
	return files
}

// splitGitPaths reads "a/old b/new" from a diff --git header. Paths with
// spaces are ambiguous there, so the ---, +++, and rename lines that follow
// override this guess.
func splitGitPaths(rest string) (string, string) {
	if strings.HasPrefix(rest, `"`) {
		if old, remainder, ok := cutQuoted(rest); ok {
			newPath, _, _ := cutQuoted(strings.TrimSpace(remainder))
			return strings.TrimPrefix(old, "a/"), strings.TrimPrefix(newPath, "b/")
		}
	}
	if len(rest)%2 == 1 {
		half := len(rest) / 2
		if rest[half] == ' ' && strings.TrimPrefix(rest[:half], "a/") == strings.TrimPrefix(rest[half+1:], "b/") {
			path := strings.TrimPrefix(rest[:half], "a/")
			return path, path
		}
	}
	if index := strings.LastIndex(rest, " b/"); index >= 0 {
		return strings.TrimPrefix(rest[:index], "a/"), rest[index+3:]
	}
	return rest, rest
}

func cutQuoted(value string) (string, string, bool) {
	for index := 1; index < len(value); index++ {
		if value[index] == '\\' {
			index++
			continue
		}
		if value[index] == '"' {
			unquoted, err := strconv.Unquote(value[:index+1])
			return unquoted, value[index+1:], err == nil
		}
	}
	return "", "", false
}

func diffPath(value string) string {
	value = strings.TrimSuffix(value, "\t")
	if before, _, found := strings.Cut(value, "\t"); found {
		value = before
	}
	if value == "/dev/null" {
		return ""
	}
	if strings.HasPrefix(value, `"`) {
		if unquoted, err := strconv.Unquote(value); err == nil {
			value = unquoted
		}
	}
	if len(value) > 2 && (value[:2] == "a/" || value[:2] == "b/") {
		return value[2:]
	}
	return value
}

// parseHunk reads "@@ -12,7 +12,9 @@ heading". An omitted count is 1.
func parseHunk(line string) (oldStart, oldCount, newStart, newCount int) {
	fields := strings.Fields(line)
	for _, field := range fields[1:] {
		switch {
		case strings.HasPrefix(field, "-"):
			oldStart, oldCount = hunkRange(field[1:])
		case strings.HasPrefix(field, "+"):
			newStart, newCount = hunkRange(field[1:])
			return oldStart, oldCount, newStart, newCount
		}
	}
	return oldStart, oldCount, newStart, newCount
}

func hunkRange(value string) (start, count int) {
	startText, countText, hasCount := strings.Cut(value, ",")
	start, _ = strconv.Atoi(startText)
	count = 1
	if hasCount {
		count, _ = strconv.Atoi(countText)
	}
	return start, count
}

func unquotePath(value string) string {
	if strings.HasPrefix(value, `"`) {
		if unquoted, err := strconv.Unquote(value); err == nil {
			return unquoted
		}
	}
	return value
}
