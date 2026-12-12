package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReviewRelatedTestContext(t *testing.T) {
	h := newHarness()
	h.files[1] = "module/src/main/java/team/Service.java"
	h.diff = strings.ReplaceAll(h.diff, "README.md", h.files[1])
	h.sources = map[string]string{
		"main_test.go":    "package main\nfunc TestExample(t *testing.T) {}\n",
		"other_test.go":   "package main\nfunc TestAnother(t *testing.T) {}\n",
		"ignored_test.go": "excluded by repository configuration",
		"module/src/test/java/team/ServiceTest.java": "class ServiceTest {}",
		".pr_agent.toml": "[ignore]\nglob = ['ignored_test.go']\n",
	}
	h.directories = map[string]string{
		".": `[
			{"type":"file","name":"other_test.go","path":"other_test.go"},
			{"type":"file","name":"ignored_test.go","path":"ignored_test.go"},
			{"type":"file","name":"outside_test.go","path":"vendor/outside_test.go"},
			{"type":"symlink","name":"link_test.go","path":"link_test.go"},
			{"type":"file","name":"main_test.go","path":"main_test.go"}
		]`,
		"module/src/test/java/team": `[
			{"type":"file","name":"ServiceTest.java","path":"module/src/test/java/team/ServiceTest.java"},
			{"type":"file","name":"OtherTest.java","path":"module/src/test/java/team/OtherTest.java"}
		]`,
	}
	if err := run(t.Context(), []string{"review", "--context-bytes=0", "--test-context-bytes=256", "--dry-run"},
		mockEnv, io.Discard, io.Discard, h); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range h.lastTests {
		got = append(got, f.Path)
	}
	want := []string{"main_test.go", "module/src/test/java/team/ServiceTest.java", "other_test.go"}
	if !slices.Equal(got, want) || !strings.Contains(h.lastPrompt, "bounded") || h.llmCalls != 1 {
		t.Fatalf("unexpected test context %v", got)
	}
	if slices.Contains(h.contentReads, "ignored_test.go") ||
		slices.Contains(h.contentReads, "link_test.go") || slices.Contains(h.contentReads, "vendor/outside_test.go") ||
		slices.Contains(h.contentReads, "module/src/test/java/team/OtherTest.java") {
		t.Fatalf("read tests outside the intended files: %v", h.contentReads)
	}
	if h.writes != 0 || h.inlineWrites != 0 {
		t.Fatal("dry run wrote to Gitea")
	}
}

func TestTestContextBudgetAndMissingDirectory(t *testing.T) {
	h := newHarness()
	h.directories = map[string]string{".": `[
		{"type":"file","name":"main_test.go","path":"main_test.go"},
		{"type":"file","name":"sub_test.go","path":"sub_test.go"}
	]`}
	h.sources = map[string]string{"main_test.go": "test", "sub_test.go": "more"}
	args := []string{"review", "--test-context-bytes=5", "--context-bytes=0", "--repo-settings=false", "--dry-run"}
	if err := run(t.Context(), args, mockEnv, io.Discard, io.Discard, h); err != nil {
		t.Fatal(err)
	}
	if len(h.lastTests) != 1 || h.lastTests[0].Path != "main_test.go" {
		t.Fatalf("did not honor test byte limit: %v", h.lastTests)
	}
	h.directories = nil
	if err := run(t.Context(), args, mockEnv, io.Discard, io.Discard, h); err != nil {
		t.Fatal(err)
	}
	if len(h.lastTests) != 0 {
		t.Fatalf("missing directory yielded tests: %v", h.lastTests)
	}
}

func TestOpenedOnlyReviewGate(t *testing.T) {
	for _, item := range []struct {
		event, action         string
		wantModel, wantWrites int
	}{
		{"pull_request", "opened", 1, 1},
		{"pull_request", "reopened", 0, 0},
		{"pull_request", "synchronized", 0, 0},
		{"pull_request_comment", "created", 0, 0},
	} {
		t.Run(item.action, func(t *testing.T) {
			payload := fmt.Appendf(nil,
				`{"action":%q,"pull_request":{"number":123,"head":{"sha":%q}},"repository":{"full_name":"engineering/widgets"}}`,
				item.action, headSHA)
			file := filepath.Join(t.TempDir(), "event.json")
			if err := os.WriteFile(file, payload, 0600); err != nil {
				t.Fatal(err)
			}
			fixtureEnv := webhookTestEnv(payload, "alice")
			env := func(name string) string {
				if name == "GITEA_PR_COMMANDS" {
					return "describe,generate_labels"
				}
				return fixtureEnv(name)
			}
			h := newHarness()
			var out bytes.Buffer
			err := run(t.Context(), []string{"event", "--opened-only", "--event=" + item.event, "--payload=" + file,
				"--test-context-bytes=0", "--fail-on-findings"}, env, &out, io.Discard, h)
			if item.wantModel == 0 && err != nil || item.wantModel > 0 && !errors.Is(err, errReviewFindings) {
				t.Fatalf("unexpected gate result: %v", err)
			}
			if h.llmCalls != item.wantModel || h.writes != item.wantWrites || h.inlineWrites != item.wantWrites {
				t.Fatalf("unexpected calls: model=%d writes=%d inline=%d", h.llmCalls, h.writes, h.inlineWrites)
			}
		})
	}
}

func TestReviewGateSeparatesCleanAndInvalidResults(t *testing.T) {
	h := newHarness()
	h.complete = `{"summary":"No changes required.","findings":[]}`
	args := []string{"review", "--fail-on-findings", "--dry-run"}
	if err := run(t.Context(), args, mockEnv, io.Discard, io.Discard, h); err != nil {
		t.Fatal(err)
	}
	h.complete = "invalid model data"
	err := run(t.Context(), args, mockEnv, io.Discard, io.Discard, h)
	if err == nil || errors.Is(err, errReviewFindings) {
		t.Fatalf("invalid model result was not reported as technical failure: %v", err)
	}
}
