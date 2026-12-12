package httpapi

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type countingTransport struct {
	calls int
}

func (t *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.calls++
	return &http.Response{
		StatusCode: 302, Header: http.Header{"Location": {"https://unrelated.test/redirect"}},
		Body: io.NopCloser(strings.NewReader("")), Request: r,
	}, nil
}

func TestClientRestrictsOriginAndBasePath(t *testing.T) {
	base, err := ParseBase("https://gitea.test:8443/scm")
	if err != nil {
		t.Fatal(err)
	}
	next := &countingTransport{}
	client := NewHTTPClient(base, "", next)
	for _, address := range []string{
		"https://unrelated.test:8443/scm/api",
		"https://gitea.test:443/scm/api",
		"http://gitea.test:8443/scm/api",
		"https://gitea.test:8443/scm-other/api",
		"https://gitea.test:8443/scm/../api",
		"https://user@gitea.test:8443/scm/api",
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(req); err == nil || !strings.Contains(err.Error(), "outside configured API base URL") {
			t.Fatalf("unexpected result for %s: %v", address, err)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base.String()+"/api", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "unrelated.test"
	if _, err := client.Do(req); err == nil {
		t.Fatal("accepted a mismatched host header")
	}
	if next.calls != 0 {
		t.Fatalf("blocked requests reached the transport: %d", next.calls)
	}
	req.Host = base.Host
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusFound || next.calls != 1 {
		t.Fatalf("unexpected redirect behavior: status=%d calls=%d", res.StatusCode, next.calls)
	}
}

func TestProductionTransportIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://unrelated.test:8080")
	t.Setenv("HTTPS_PROXY", "http://unrelated.test:8080")
	base, err := ParseBase("https://llm.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	for _, socket := range []string{"", "/run/pr-agent/llm.sock"} {
		client := NewHTTPClient(base, socket, nil)
		transport := client.Transport.(*baseTransport).next.(*http.Transport)
		if transport.Proxy != nil {
			t.Fatalf("transport for %q is configured to proxy", socket)
		}
	}
}

func TestClientRejectsAmbiguousEndpointPath(t *testing.T) {
	base, err := ParseBase("https://llm.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	next := &countingTransport{}
	client := Client{Base: base, HTTP: NewHTTPClient(base, "", next)}
	for _, endpoint := range []string{"https://unrelated.test/", "//unrelated.test/file", "/../file", "/foo\\bar", "/foo\nbar"} {
		if _, _, err := client.Do(t.Context(), http.MethodGet, endpoint, nil, nil, 128); err == nil {
			t.Fatalf("accepted endpoint %q", endpoint)
		}
	}
	if next.calls != 0 {
		t.Fatal("invalid endpoints reached the transport")
	}
}
