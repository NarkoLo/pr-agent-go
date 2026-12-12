package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pr-agent-go/internal/gitea"
)

const (
	headSHA     = "0123456789012345678901234567890123456789"
	baseSHA     = "abcdef0123456789abcdef0123456789abcdef01"
	originalPR  = "Human-written explanation.\n"
	repoPath    = "/gitea/api/v1/repos/engineering/widgets"
	pullPath    = repoPath + "/pulls/123"
	commentPath = repoPath + "/issues/123/comments"
	sampleDiff  = "diff --git a/main.go b/main.go\nindex 111..222 100644\n--- a/main.go\n+++ b/main.go\n" +
		"@@ -3 +3,2 @@ func example() {\n-old()\n+first()\n+second()\n" +
		"diff --git a/README.md b/README.md\nindex 111..222 100644\n--- a/README.md\n+++ b/README.md\n" +
		"@@ -1 +1 @@\n-Old\n+New\n"
	sampleReview = `{"summary":"One issue in the changed code.","findings":[{"path":"main.go","line":4,"title":"Handle the return value","detail":"Check and propagate the error before proceeding."}]}`
)

type testComment struct {
	id, userID int64
	body       string
}

type harness struct {
	files             []string
	diff, body        string
	comments          []testComment
	complete          string
	finishReason      string
	head              string
	expectedDiff      string
	lastPrompt        string
	lastSources       []sourceFile
	lastTests         []sourceFile
	lastInstructions  string
	lastLocation      string
	selectedLabels    []int64
	sources           map[string]string
	directories       map[string]string
	contentReads      []string
	inlineBodies      []string
	inlineComments    []gitea.InlineComment
	inlineWrites      int
	staleAfterModel   bool
	staleWhileReading bool
	editWhileRunning  bool
	redirect          bool
	closed            bool
	llmCalls, writes  int
	filePages         []int
	methods           []string
}

func newHarness() *harness {
	return &harness{
		files:        []string{"main.go", "README.md"},
		diff:         sampleDiff,
		body:         originalPR,
		comments:     []testComment{{id: 9, userID: 99, body: "<!-- pr-agent-go:review -->\n\nimposter"}},
		complete:     sampleReview,
		finishReason: "stop",
		head:         headSHA,
	}
}

func (h *harness) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
	}
	badRequest := func(reason string) (*http.Response, error) {
		return nil, fmt.Errorf("mock contract: %s", reason)
	}
	readRequest := func(dest any) error {
		defer r.Body.Close()
		return json.NewDecoder(r.Body).Decode(dest)
	}
	path, method := r.URL.Path, r.Method
	if r.URL.Host == "llm.test" && path == "/v1/chat/completions" && method == "POST" {
		h.llmCalls++
		var req struct {
			Model    string
			Messages []struct{ Role, Content string }
		}
		if err := readRequest(&req); err != nil || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Authorization") != "Bearer fake-openai" || req.Model != "stub-model" ||
			len(req.Messages) != 2 || req.Messages[0].Role != "system" || req.Messages[1].Role != "user" {
			return badRequest("unexpected OpenAI request")
		}
		var input struct {
			Title, Description, Diff, Question string
			Sources                            []sourceFile `json:"head_source_files"`
			RelatedTests                       []sourceFile `json:"related_test_files"`
			Instructions                       string       `json:"repository_instructions"`
			Location                           string       `json:"location"`
		}
		expectedDiff := h.diff
		if h.expectedDiff != "" {
			expectedDiff = h.expectedDiff
		}
		if err := json.Unmarshal([]byte(req.Messages[1].Content), &input); err != nil ||
			input.Title != "Example PR" || input.Diff != expectedDiff || strings.Contains(input.Description, describeStart) {
			return badRequest("unexpected model input")
		}
		if strings.Contains(req.Messages[0].Content, askPrompt) && input.Question != "How does this work?" {
			return badRequest("missing ask question")
		}
		h.lastPrompt, h.lastSources, h.lastTests = req.Messages[0].Content, input.Sources, input.RelatedTests
		h.lastInstructions, h.lastLocation = input.Instructions, input.Location
		first := map[string]any{"message": map[string]string{"content": h.complete}, "finish_reason": h.finishReason}
		answer, _ := json.Marshal(map[string]any{"choices": []any{first}})
		return reply(200, string(answer)), nil
	}

	if r.URL.Host != "api.gitea.test" || r.Header.Get("Authorization") != "token fake-gitea" {
		return badRequest("unexpected Gitea host or authorization")
	}
	switch {
	case path == pullPath && method == "GET":
		if h.redirect {
			res := reply(302, "")
			res.Header.Set("Location", "https://another.test/redirect")
			return res, nil
		}
		head, body, state := h.head, h.body, "open"
		if h.staleAfterModel && h.llmCalls > 0 || h.staleWhileReading && len(h.filePages) > 0 {
			head = strings.Repeat("f", 40)
		}
		if h.editWhileRunning && h.llmCalls > 0 {
			body += "Additional human notes."
		}
		if h.closed {
			state = "closed"
		}
		return reply(200, fmt.Sprintf(
			`{"number":123,"title":"Example PR","body":%q,"state":%q,"head":{"sha":%q},"base":{"sha":%q}}`,
			body, state, head, baseSHA)), nil
	case path == pullPath+".diff" && method == "GET":
		return reply(200, h.diff), nil
	case path == pullPath+"/files" && method == "GET":
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil || page <= 0 || r.URL.Query().Get("limit") != "50" {
			return badRequest("missing changed-file pagination")
		}
		h.filePages = append(h.filePages, page)
		body := "null"
		// The server's effective page limit is one item.
		if page <= len(h.files) {
			data, _ := json.Marshal([]map[string]any{{"filename": h.files[page-1], "additions": 3 - page, "deletions": 1}})
			body = string(data)
		}
		res := reply(200, body)
		res.Header.Set("X-Total-Count", strconv.Itoa(len(h.files)))
		return res, nil
	case (path == repoPath+"/contents" || strings.HasPrefix(path, repoPath+"/contents/")) && method == "GET":
		name := "."
		if path != repoPath+"/contents" {
			name = strings.TrimPrefix(path, repoPath+"/contents/")
		}
		h.contentReads = append(h.contentReads, name)
		wantRef := h.head
		if name == ".pr_agent.toml" || name == "CHANGELOG.md" {
			wantRef = baseSHA
		}
		if r.URL.Query().Get("ref") != wantRef {
			return badRequest("source file not read at immutable PR head")
		}
		if body, exists := h.directories[name]; exists {
			return reply(200, body), nil
		}
		content, exists := h.sources[name]
		if !exists {
			return reply(404, "{}"), nil
		}
		data, _ := json.Marshal(map[string]any{"type": "file", "encoding": "base64",
			"size": len(content), "content": base64.StdEncoding.EncodeToString([]byte(content))})
		return reply(200, string(data)), nil
	case path == repoPath+"/labels" && method == "GET":
		res := reply(200, `[{"id":7,"name":"bug"},{"id":39,"name":"java"}]`)
		res.Header.Set("X-Total-Count", "2")
		return res, nil
	case path == repoPath+"/issues/123/labels" && method == "GET":
		labels := []any{map[string]any{"id": 39, "name": "java"}}
		for _, id := range h.selectedLabels {
			labels = append(labels, map[string]any{"id": id, "name": "bug"})
		}
		data, _ := json.Marshal(labels)
		return reply(200, string(data)), nil
	case path == repoPath+"/issues/123/labels" && method == "POST":
		var req struct{ Labels []int64 }
		if err := readRequest(&req); err != nil || !slices.Equal(req.Labels, []int64{7}) {
			return badRequest("unexpected issue label write")
		}
		h.selectedLabels = append(h.selectedLabels, req.Labels...)
		return reply(200, "[]"), nil
	case path == pullPath+"/reviews" && method == "GET":
		res := reply(200, "[]")
		if r.URL.Query().Get("page") != "1" {
			return res, nil
		}
		reviews := []any{}
		for _, body := range h.inlineBodies {
			reviews = append(reviews, map[string]any{"body": body, "state": "COMMENT", "user": map[string]int{"id": 42}})
		}
		data, _ := json.Marshal(reviews)
		return reply(200, string(data)), nil
	case path == pullPath+"/reviews" && method == "POST":
		var req struct {
			Commit      string `json:"commit_id"`
			Event, Body string
			Comments    []gitea.InlineComment
		}
		if err := readRequest(&req); err != nil || req.Commit != h.head || req.Event != "COMMENT" || len(req.Comments) == 0 {
			return badRequest("invalid submitted inline review")
		}
		for _, item := range req.Comments {
			if item.Path == "" || item.NewPosition == 0 || item.OldPosition != 0 {
				return badRequest("invalid inline anchor")
			}
		}
		h.inlineWrites++
		h.inlineBodies = append(h.inlineBodies, req.Body)
		h.inlineComments = append(h.inlineComments, req.Comments...)
		return reply(200, "{}"), nil
	case path == "/gitea/api/v1/user" && method == "GET":
		return reply(200, `{"id":42}`), nil
	case path == commentPath && method == "GET":
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil || page <= 0 {
			return badRequest("missing comment pagination")
		}
		if page > len(h.comments) {
			return reply(200, "[]"), nil
		}
		item := h.comments[page-1]
		body, _ := json.Marshal([]any{map[string]any{"id": item.id, "body": item.body, "user": map[string]int64{"id": item.userID}}})
		return reply(200, string(body)), nil
	case path == commentPath && method == "POST",
		path == repoPath+"/issues/comments/10" && method == "PATCH",
		path == pullPath && method == "PATCH":
		var req struct{ Body string }
		if err := readRequest(&req); err != nil || req.Body == "" {
			return badRequest("unexpected write payload")
		}
		h.writes++
		h.methods = append(h.methods, method+" "+path)
		switch path {
		case pullPath:
			h.body = req.Body
		case commentPath:
			h.comments = append(h.comments, testComment{id: 10, userID: 42, body: req.Body})
		default:
			h.comments[1].body = req.Body
		}
		return reply(200, "{}"), nil
	}
	return badRequest("unexpected " + method + " " + path)
}

func mockEnv(name string) string {
	return map[string]string{
		"GITEA_URL":       "https://api.gitea.test/gitea",
		"GITEA_WEB_URL":   "https://gitea.test/scm",
		"GITEA_TOKEN":     "fake-gitea",
		"CHANGE_URL":      "https://gitea.test/scm/engineering/widgets/pulls/123",
		"OPENAI_BASE_URL": "https://llm.test/v1",
		"OPENAI_API_KEY":  "fake-openai",
		"OPENAI_MODEL":    "stub-model",
	}[name]
}

func TestReviewRoundTrip(t *testing.T) {
	h := newHarness()
	var out bytes.Buffer
	invoke := func(args ...string) {
		t.Helper()
		if err := run(t.Context(), args, mockEnv, &out, io.Discard, h); err != nil {
			t.Fatal(err)
		}
	}
	invoke("review", "--expected-head", headSHA)
	if len(h.comments) != 2 || !strings.Contains(h.comments[1].body, "main.go:4") ||
		!strings.HasSuffix(h.comments[0].body, "imposter") || !slices.Equal(h.filePages, []int{1, 2}) {
		t.Fatalf("unexpected created review, ownership, or pagination: %v, %v", h.comments, h.filePages)
	}
	h.complete = strings.Replace(strings.Replace(sampleReview, "One issue", "Updated review", 1), "Handle the return value", "Check the returned error", 1)
	invoke("/improve")
	invoke("review")
	wantMethods := []string{"POST " + commentPath, "PATCH " + repoPath + "/issues/comments/10"}
	if h.inlineWrites != 1 || h.writes != 2 || !slices.Equal(h.methods, wantMethods) || !strings.Contains(h.comments[1].body, "Updated review") {
		t.Fatalf("retry did not update the bot comment in place: %v", h.methods)
	}
	if !strings.Contains(out.String(), "engineering/widgets#123") {
		t.Fatal("missing CLI success message")
	}
}

func TestDescribeAndAsk(t *testing.T) {
	t.Run("managed description", func(t *testing.T) {
		h := newHarness()
		h.complete = "This changes the example.\n\n<!-- model marker -->"
		for i := 0; i < 2; i++ {
			if err := run(t.Context(), []string{"describe", "--update-description"}, mockEnv, io.Discard, io.Discard, h); err != nil {
				t.Fatal(err)
			}
		}
		if h.writes != 1 || !strings.HasPrefix(h.body, originalPR) || !strings.Contains(h.body, "&lt;!-- model marker") ||
			strings.Count(h.body, describeStart) != 1 || !strings.Contains(h.body, "This changes the example.") {
			t.Fatalf("unexpected PR description: %q", h.body)
		}
	})
	t.Run("ask dry run", func(t *testing.T) {
		h := newHarness()
		h.complete = "The code now has two calls."
		var out bytes.Buffer
		err := run(t.Context(), []string{"ask", "--question", "How does this work?", "--dry-run"}, mockEnv, &out, io.Discard, h)
		if err != nil || h.writes != 0 || h.llmCalls != 1 || !strings.Contains(out.String(), h.complete) {
			t.Fatalf("unexpected dry run: output=%q writes=%d error=%v", &out, h.writes, err)
		}
	})
}

func TestFailureDoesNotPublish(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*harness)
		args      []string
		wantError string
		llmCalls  int
	}{
		{"missing file", func(h *harness) { h.files[1] = "missing.go" }, nil, "missing changed file", 0},
		{"missing complete hunk", func(h *harness) {
			h.diff = strings.Replace(h.diff, "+3,2", "+3", 1)
			h.diff = strings.Replace(h.diff, "+second()\n", "", 1)
		}, nil, "line counts disagree", 0},
		{"truncated diff", func(h *harness) { h.diff = strings.TrimSuffix(h.diff, "+New\n") }, nil, "incomplete Git diff", 0},
		{"diff exceeds limit", func(_ *harness) {}, []string{"review", "--max-diff-bytes", "20"}, "response exceeds", 0},
		{"head differs from job", func(_ *harness) {}, []string{"review", "--expected-head", strings.Repeat("e", 40)}, "expected-head", 0},
		{"redirect", func(h *harness) { h.redirect = true }, nil, "HTTP 302", 0},
		{"changed during diff fetch", func(h *harness) { h.staleWhileReading = true }, nil, "changed during the run", 0},
		{"changed during inference", func(h *harness) { h.staleAfterModel = true }, nil, "changed during the run", 1},
		{"human edit during inference", func(h *harness) { h.editWhileRunning = true }, []string{"describe", "--update-description"}, "description changed", 1},
		{"partial model answer", func(h *harness) { h.finishReason = "length" }, nil, "usable answer", 1},
		{"invalid anchor", func(h *harness) { h.complete = strings.Replace(sampleReview, `"line":4`, `"line":400`, 1) }, nil, "added diff line", 1},
		{"foreign origin", func(_ *harness) {}, []string{"review", "--pr-url", "https://another.test/scm/engineering/widgets/pulls/123"}, "must match", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness()
			tc.change(h)
			args := tc.args
			if args == nil {
				args = []string{"review"}
			}
			err := run(t.Context(), args, mockEnv, io.Discard, io.Discard, h)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || h.writes != 0 || h.inlineWrites != 0 || h.llmCalls != tc.llmCalls {
				t.Fatalf("unexpected result: writes=%d model calls=%d error=%v", h.writes, h.llmCalls, err)
			}
		})
	}
}

func TestPRWithoutWork(t *testing.T) {
	for _, closed := range []bool{false, true} {
		h := newHarness()
		h.closed, h.files, h.diff = closed, nil, ""
		if err := run(t.Context(), []string{"review"}, mockEnv, io.Discard, io.Discard, h); err != nil {
			t.Fatal(err)
		}
		if h.writes != 0 || h.llmCalls != 0 {
			t.Fatalf("called model or wrote on a PR without work")
		}
	}
}

func BenchmarkReview(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if err := run(context.Background(), []string{"review"}, mockEnv, io.Discard, io.Discard, newHarness()); err != nil {
			b.Fatal(err)
		}
	}
}

func TestGoAndJavaReview(t *testing.T) {
	h := newHarness()
	h.files[1] = "src/main/java/Service.java"
	h.diff = strings.ReplaceAll(strings.ReplaceAll(h.diff, "README.md", h.files[1]), "-Old\n+New", "-void close() {}\n+void close() { throw new IllegalStateException(); }")
	h.sources = map[string]string{
		"main.go":  "package main\n\nfunc example() {\n first()\n second()\n}\n",
		h.files[1]: "final class Service {\n void close() { throw new IllegalStateException(); }\n}\n",
	}
	h.complete = strings.Replace(sampleReview, "]}", `,{"path":"src/main/java/Service.java","line":1,"title":"Restore cleanup","detail":"Throwing here leaves the owned resource open."}]}`, 1)
	if err := run(t.Context(), []string{"review"}, mockEnv, io.Discard, io.Discard, h); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.lastPrompt, goReviewPrompt) || !strings.Contains(h.lastPrompt, javaReviewPrompt) ||
		len(h.lastSources) != 2 || len(h.inlineComments) != 2 || h.inlineComments[1].Path != h.files[1] ||
		h.inlineComments[1].NewPosition != 1 || h.inlineWrites != 1 {
		t.Fatalf("incomplete Go and Java review, sources=%v inline=%v", h.lastSources, h.inlineComments)
	}
}

func TestIncrementalReview(t *testing.T) {
	h := newHarness()
	for i := 0; i < 3; i++ {
		if i == 1 {
			h.head = strings.Repeat("e", 40)
			h.diff = strings.Replace(h.diff, "+New\n", "+Updated\n", 1)
			h.expectedDiff = h.diff[strings.Index(h.diff, "diff --git a/README.md"):]
			h.complete = `{"summary":"Updated the readme.","findings":[]}`
		}
		if err := run(t.Context(), []string{"review", "--incremental"}, mockEnv, io.Discard, io.Discard, h); err != nil {
			t.Fatal(err)
		}
	}
	if h.llmCalls != 2 || h.inlineWrites != 1 || len(h.comments) != 2 ||
		!strings.Contains(h.comments[1].body, "main.go:4") {
		t.Fatalf("incremental review lost state or repeated work: calls=%d inline=%d", h.llmCalls, h.inlineWrites)
	}
}
