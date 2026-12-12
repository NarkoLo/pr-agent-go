package diff

import (
	"strings"
	"testing"
)

func TestGitDiffVariants(t *testing.T) {
	const raw = `diff --git "a/\321\202.txt" "b/\321\202.txt"
new file mode 100644
index 0000..abcd
--- /dev/null
+++ "b/\321\202.txt"
@@ -0,0 +1,2 @@
+first
+second
\ No newline at end of file
diff --git a/file b/name b/file b/name
old mode 100644
new mode 100755
diff --git a/old name b/new name
similarity index 100%
rename from old name
rename to new name
diff --git a/picture.png b/picture.png
index 111..222 100644
Binary files a/picture.png and b/picture.png differ
diff --git a/removed b/removed
deleted file mode 100644
index abcd..0000
--- a/removed
+++ /dev/null
@@ -1 +0,0 @@
-removed
diff --git a/two b/two
index 111..222 100644
--- a/two
+++ b/two
@@ -2,0 +3 @@
+first
@@ -10 +11,2 @@ subsection
 same
+second
`
	patch, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if adds, deletes, ok := patch.FileStats("two"); !ok || adds != 2 || deletes != 0 || len(patch) != 6 {
		t.Fatalf("invalid changed-file inventory: %v", patch)
	}
	if !patch.HasAddedLine("т.txt", 2) || !patch.HasAddedLine("two", 3) || !patch.HasAddedLine("two", 12) ||
		patch.HasAddedLine("two", 11) || patch.HasAddedLine("two", 4) || patch.HasAddedLine("removed", 1) {
		t.Fatalf("invalid added-line lookup")
	}
}

func TestInvalidHunks(t *testing.T) {
	const start = "diff --git a/test b/test\n--- a/test\n+++ b/test\n"
	for _, raw := range []string{
		"<!DOCTYPE html>",
		start + "@@ -1 +1,2 @@\n-first\n+first\n",
		start + "@@ -1 +1 @@\n-first\n+first",
		start + "@@ -1 +1 @@\n-first\n+first\n+extra\n",
		start + "@@ -1 +1 @@\n-first\n+first\n@@ -1 +1 @@\n-first\n+first\n",
		strings.Repeat(start+"@@ -1 +1 @@\n-old\n+new\n", 2),
	} {
		if _, err := Parse(raw); err == nil {
			t.Fatalf("accepted invalid patch %q", raw)
		}
	}
}

func TestTypeChangeDiff(t *testing.T) {
	const raw = `diff --git a/value b/value
deleted file mode 100644
--- a/value
+++ /dev/null
@@ -1 +0,0 @@
-old content
diff --git a/value b/value
new file mode 120000
--- /dev/null
+++ b/value
@@ -0,0 +1 @@
+symlink-target
`
	patch, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if adds, deletes, ok := patch.FileStats("value"); !ok || adds != 1 || deletes != 1 {
		t.Fatalf("unexpected type change statistics: %v", patch)
	}
	if !patch.HasAddedLine("value", 1) || !patch.HasLineRange("value", 1, 1, "old") ||
		patch.FileDiff("value") != raw {
		t.Fatalf("type change dropped a diff section: %v", patch)
	}
}
