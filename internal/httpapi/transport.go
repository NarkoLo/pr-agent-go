package httpapi

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// NewHTTPClient confines one client, and therefore its credentials, to one base URL.
func NewHTTPClient(base *url.URL, socket string, transport http.RoundTripper) *http.Client {
	if transport == nil {
		dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		direct := &http.Transport{
			DialContext:         dialer.DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        4,
			IdleConnTimeout:     30 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		}
		if socket != "" {
			direct.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socket)
			}
		}
		transport = direct
	}
	return &http.Client{
		Transport: &baseTransport{base: *base, next: transport},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type baseTransport struct {
	base url.URL
	next http.RoundTripper
}

func (t *baseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != t.base.Scheme || !strings.EqualFold(r.URL.Host, t.base.Host) ||
		(r.Host != "" && !strings.EqualFold(r.Host, t.base.Host)) || r.URL.User != nil || r.URL.Opaque != "" ||
		!strings.HasPrefix(r.URL.Path, t.base.Path+"/") || path.Clean(r.URL.Path) != r.URL.Path {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("request is outside configured API base URL")
	}
	return t.next.RoundTrip(r)
}
