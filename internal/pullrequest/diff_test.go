package pullrequest

import "testing"

const sampleDiff = `diff --git a/internal/app.go b/internal/app.go
index 1111111..2222222 100644
--- a/internal/app.go
+++ b/internal/app.go
@@ -10,4 +10,5 @@ func main() {
 	keep()
-	old()
+	updated()
+	added()
 	tail()
\ No newline at end of file
diff --git a/old name.txt b/new name.txt
similarity index 90%
rename from old name.txt
rename to new name.txt
@@ -1 +1 @@
-a
+b
diff --git a/gone.go b/gone.go
deleted file mode 100644
--- a/gone.go
+++ /dev/null
@@ -1,2 +0,0 @@
-x
-y
diff --git a/logo.png b/logo.png
new file mode 100644
Binary files /dev/null and b/logo.png differ
`

func TestParseDiff(t *testing.T) {
	files := ParseDiff([]byte(sampleDiff))
	if len(files) != 4 {
		t.Fatalf("files = %d", len(files))
	}
	app := files[0]
	if app.Path != "internal/app.go" || app.Status != DiffModified || app.Additions != 2 || app.Deletions != 1 {
		t.Fatalf("app = %+v", app)
	}
	want := []DiffLine{
		{Kind: DiffHunk, Text: "func main() {"},
		{Kind: DiffContext, Old: 10, New: 10, Text: "\tkeep()"},
		{Kind: DiffRemoved, Old: 11, Text: "\told()"},
		{Kind: DiffAdded, New: 11, Text: "\tupdated()"},
		{Kind: DiffAdded, New: 12, Text: "\tadded()"},
		{Kind: DiffContext, Old: 12, New: 13, Text: "\ttail()"},
		{Kind: DiffNote, Text: "No newline at end of file"},
	}
	if len(app.Lines) != len(want) {
		t.Fatalf("lines = %+v", app.Lines)
	}
	for index := range want {
		if app.Lines[index] != want[index] {
			t.Fatalf("line %d = %+v, want %+v", index, app.Lines[index], want[index])
		}
	}
	if files[1].Path != "new name.txt" || files[1].OldPath != "old name.txt" || files[1].Status != DiffRenamed {
		t.Fatalf("rename = %+v", files[1])
	}
	if files[2].Path != "gone.go" || files[2].Status != DiffDeleted || files[2].Deletions != 2 {
		t.Fatalf("delete = %+v", files[2])
	}
	if files[3].Path != "logo.png" || !files[3].Binary || files[3].Status != DiffCreated {
		t.Fatalf("binary = %+v", files[3])
	}
}

func TestSplitGitPaths(t *testing.T) {
	cases := []struct{ in, old, new string }{
		{"a/x.go b/x.go", "x.go", "x.go"},
		{"a/dir with space/f b/dir with space/f", "dir with space/f", "dir with space/f"},
		{`"a/t\tab" "b/t\tab"`, "t\tab", "t\tab"},
		{"a/old b/new", "old", "new"},
	}
	for _, tc := range cases {
		old, newPath := splitGitPaths(tc.in)
		if old != tc.old || newPath != tc.new {
			t.Errorf("splitGitPaths(%q) = %q, %q", tc.in, old, newPath)
		}
	}
}

func TestParseDiffEdgeCases(t *testing.T) {
	// A blank context line with its leading space stripped, a hunk without
	// counts, and a quoted rename.
	raw := "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,3 @@\n one\n\n-three\n+THREE\n" +
		"@@ -9 +9 @@\n-x\n+y\n" +
		"diff --git \"a/t\\tab\" \"b/new\\tname\"\nsimilarity index 100%\nrename from \"t\\tab\"\nrename to \"new\\tname\"\n"
	files := ParseDiff([]byte(raw))
	if len(files) != 2 {
		t.Fatalf("files = %+v", files)
	}
	lines := files[0].Lines
	if len(lines) != 8 || lines[2].Kind != DiffContext || lines[2].Old != 2 || lines[2].New != 2 || lines[4].New != 3 {
		t.Fatalf("lines = %+v", lines)
	}
	if lines[6].Kind != DiffRemoved || lines[6].Old != 9 || lines[7].New != 9 {
		t.Fatalf("count-less hunk = %+v", lines[5:])
	}
	if files[1].OldPath != "t\tab" || files[1].Path != "new\tname" || files[1].Status != DiffRenamed {
		t.Fatalf("rename = %+v", files[1])
	}
}
