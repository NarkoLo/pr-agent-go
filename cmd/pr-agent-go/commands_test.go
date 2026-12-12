package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSignedWebhookAutomation(t *testing.T) {
	json := fmt.Sprintf(`{"action":"synchronized","pull_request":{"number":123,"head":{"sha":%q}},"repository":{"full_name":"engineering/widgets"}}`, headSHA)
	cases := []struct {
		name, json, event, user string
		sync                    bool
		want                    []string
	}{
		{"skip sync by default", json, "pull_request", "", false, nil},
		{"sync", json, "pull_request", "", true, []string{"review", "--pr-url=https://api.gitea.test/gitea/engineering/widgets/pulls/123", "--expected-head=" + headSHA, "--incremental"}},
		{"comment ask", `{"action":"created","issue":{"number":123,"pull_request":{}},"repository":{"full_name":"engineering/widgets"},"comment":{"body":"/ask How does this work?"},"sender":{"login":"alice"}}`,
			"issue_comment", "alice", false, []string{"ask", "--pr-url=https://api.gitea.test/gitea/engineering/widgets/pulls/123", "--question=How does this work?"}},
		{"ignore unauthorized actor", `{"action":"created","issue":{"number":123,"pull_request":{}},"repository":{"full_name":"engineering/widgets"},"comment":{"body":"/review"},"sender":{"login":"external"}}`,
			"issue_comment", "alice", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.json)
			env := webhookTestEnv(body, tc.user)
			got, err := eventCommands(body, tc.event, env, eventMode{onSync: tc.sync})
			if err != nil || (tc.want == nil && len(got) != 0) ||
				(tc.want != nil && (len(got) != 1 || !slices.Equal(got[0], tc.want))) {
				t.Fatalf("event dispatch = %v, %v", got, err)
			}
			if _, err := eventCommands(append(body, '\n'), tc.event, env, eventMode{onSync: tc.sync}); err == nil {
				t.Fatal("accepted payload with invalid signature")
			}
		})
	}
	t.Run("dispatch review through CLI", func(t *testing.T) {
		body := []byte(strings.Replace(json, "synchronized", "opened", 1))
		file := filepath.Join(t.TempDir(), "payload.json")
		if err := os.WriteFile(file, body, 0600); err != nil {
			t.Fatal(err)
		}
		h := newHarness()
		if err := run(t.Context(), []string{"event", "--event", "pull_request", "--payload", file},
			webhookTestEnv(body, ""), io.Discard, io.Discard, h); err != nil {
			t.Fatal(err)
		}
		if h.inlineWrites != 1 || h.writes != 1 {
			t.Fatal("event did not publish the review")
		}
	})
}

func webhookTestEnv(body []byte, user string) func(string) string {
	mac := hmac.New(sha256.New, []byte("test-secret"))
	mac.Write(body)
	return func(name string) string {
		switch name {
		case "GITEA_WEBHOOK_SECRET":
			return "test-secret"
		case "GITEA_WEBHOOK_SIGNATURE":
			return hex.EncodeToString(mac.Sum(nil))
		case "GITEA_COMMAND_USERS":
			return user
		default:
			return mockEnv(name)
		}
	}
}

func TestRepositorySettingsFromBase(t *testing.T) {
	h := newHarness()
	h.sources = map[string]string{".pr_agent.toml": `
[config]
response_language = "ru-RU"
publish_output = false
[ignore]
glob = [
    '**/README.md', # review only source files
]
regex = ['^vendor/']
[pr_reviewer]
extra_instructions = """
Preserve errors.
Include concrete context.
"""
[unused]
some = { enabled = true, items = ["x", "y"] }
`}
	h.expectedDiff = h.diff[:strings.Index(h.diff, "diff --git a/README.md")]
	if err := run(t.Context(), []string{"review"}, mockEnv, io.Discard, io.Discard, h); err != nil {
		t.Fatal(err)
	}
	if h.writes != 0 || h.inlineWrites != 0 || h.llmCalls != 1 || !strings.Contains(h.lastPrompt, "ru-RU") ||
		!strings.Contains(h.lastInstructions, "Preserve errors.") {
		t.Fatalf("ignored base settings, prompt=%q instructions=%q", h.lastPrompt, h.lastInstructions)
	}
}

func TestSupplementaryPRCommands(t *testing.T) {
	t.Run("labels add only missing", func(t *testing.T) {
		h := newHarness()
		h.complete = `{"labels":["bug","java","bug"]}`
		for i := 0; i < 2; i++ {
			if err := run(t.Context(), []string{"generate_labels"}, mockEnv, io.Discard, io.Discard, h); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(h.selectedLabels, []int64{7}) {
			t.Fatalf("label writes: %v", h.selectedLabels)
		}
	})
	t.Run("question about a line", func(t *testing.T) {
		h := newHarness()
		h.expectedDiff = h.diff[:strings.Index(h.diff, "diff --git a/README.md")]
		h.complete = "The second call runs only if the first returns."
		if err := run(t.Context(), []string{"ask_line", "--location=main.go:4", "--question=When does this execute?"},
			mockEnv, io.Discard, io.Discard, h); err != nil {
			t.Fatal(err)
		}
		if h.lastLocation != "main.go:4" || h.writes != 1 {
			t.Fatal("line question was not delivered")
		}
	})
	t.Run("changelog uses base file", func(t *testing.T) {
		h := newHarness()
		h.sources = map[string]string{"CHANGELOG.md": "## Unreleased\n"}
		h.complete = "- Preserve error information."
		if err := run(t.Context(), []string{"update_changelog"}, mockEnv, io.Discard, io.Discard, h); err != nil {
			t.Fatal(err)
		}
		if len(h.lastSources) != 1 || h.lastSources[0].Content != "## Unreleased\n" || h.writes != 1 {
			t.Fatal("changelog draft was not based on repository context")
		}
	})
}

func TestDocumentationSuggestions(t *testing.T) {
	h := newHarness()
	h.complete = `{"summary":"Document the cleanup contract.","findings":[{"path":"main.go","line":4,"title":"Document ownership","detail":"// second releases the owned resource."}]}`
	if err := run(t.Context(), []string{"add_docs"}, mockEnv, io.Discard, io.Discard, h); err != nil {
		t.Fatal(err)
	}
	if h.inlineWrites != 1 || len(h.inlineComments) != 1 ||
		!strings.Contains(h.inlineComments[0].Body, "second releases the owned resource") ||
		!strings.Contains(h.comments[1].body, "Documentation suggestions") {
		t.Fatalf("unexpected documentation suggestions: %v %v", h.inlineComments, h.comments)
	}
}

func TestMissingAPIConfigurationStopsBeforeNetwork(t *testing.T) {
	for _, scenario := range []struct{ key, value, want string }{
		{"OPENAI_BASE_URL", "", "OPENAI_BASE_URL:"},
		{"PR_AGENT_REQUIRE_SOCKETS", "1", "requires PR_AGENT_SOCKET_DIR"},
	} {
		t.Run(scenario.key, func(t *testing.T) {
			env := func(name string) string {
				if name == scenario.key {
					return scenario.value
				}
				return mockEnv(name)
			}
			replay := &contractReplay{}
			err := run(t.Context(), []string{"review"}, env, io.Discard, io.Discard, replay)
			if err == nil || !strings.Contains(err.Error(), scenario.want) || replay.mismatch != nil {
				t.Fatalf("bad configuration was not rejected before the first request: %v", err)
			}
		})
	}
}
