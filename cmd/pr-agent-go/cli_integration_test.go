package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

func TestBuiltCLIOverHTTP(t *testing.T) {
	binary := os.Getenv("PR_AGENT_GO_BIN")
	if binary == "" {
		t.Skip("set PR_AGENT_GO_BIN to test the built executable over loopback HTTP")
	}

	h := newHarness()
	var mu sync.Mutex
	publish := make(chan string, 1)
	handler := func(host string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			r.URL.Host = host
			res, err := h.RoundTrip(r)
			if err != nil {
				t.Error(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer res.Body.Close()
			for name, values := range res.Header {
				for _, value := range values {
					w.Header().Add(name, value)
				}
			}
			w.WriteHeader(res.StatusCode)
			if r.Method == http.MethodPost && r.URL.Path == commentPath {
				select {
				case publish <- h.comments[1].body:
				default:
					t.Error("duplicate write")
				}
			}
			if _, err := io.Copy(w, res.Body); err != nil {
				t.Error(err)
			}
		}
	}

	gitea := httptest.NewServer(handler("api.gitea.test"))
	defer gitea.Close()
	llm := httptest.NewServer(handler("llm.test"))
	defer llm.Close()
	cmd := exec.CommandContext(t.Context(), binary, "review", "--expected-head", headSHA, "--fail-on-findings")
	cmd.Env = []string{
		"GITEA_URL=" + gitea.URL + "/gitea",
		"CHANGE_URL=" + gitea.URL + "/gitea/engineering/widgets/pulls/123",
		"GITEA_TOKEN=fake-gitea",
		"OPENAI_BASE_URL=" + llm.URL + "/v1",
		"OPENAI_API_KEY=fake-openai",
		"OPENAI_MODEL=stub-model",
	}
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 3 || !strings.Contains(string(out), "Published review") {
		t.Fatalf("expected findings exit code and publication: %v\n%s", err, out)
	}
	select {
	case body := <-publish:
		if !strings.Contains(body, "main.go:4") {
			t.Fatalf("unexpected Gitea comment: %q", body)
		}
	default:
		t.Fatal("no Gitea comment received")
	}
}
