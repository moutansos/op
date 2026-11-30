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
