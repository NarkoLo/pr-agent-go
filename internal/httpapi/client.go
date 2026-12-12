package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
)

type Client struct {
	HTTP          *http.Client
	Base          *url.URL
	Authorization string
}

type StatusError struct {
	Method, Endpoint string
	Code             int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s returned HTTP %d", e.Method, e.Endpoint, e.Code)
}

type SizeError struct {
	Method, Endpoint string
	Limit            int64
}

func (e *SizeError) Error() string {
	return fmt.Sprintf("%s %s response exceeds %d bytes", e.Method, e.Endpoint, e.Limit)
}

func ParseBase(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.RawPath != "" {
		return nil, fmt.Errorf("expected an HTTP(S) base URL with an optional clean path")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if u.Path != "" && path.Clean(u.Path) != u.Path {
		return nil, fmt.Errorf("expected a clean base URL path")
	}
	return u, nil
}

func (c Client) Do(ctx context.Context, method, endpoint string, query url.Values, input any, limit int64) ([]byte, http.Header, error) {
	if !strings.HasPrefix(endpoint, "/") || path.Clean(endpoint) != endpoint ||
		strings.ContainsAny(endpoint, "\\\x00\r\n") {
		return nil, nil, fmt.Errorf("invalid API endpoint path")
	}
	target := *c.Base
	target.Path += endpoint
	target.RawQuery = query.Encode()

	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, nil, err
	}
	if c.Authorization != "" {
		req.Header.Set("Authorization", c.Authorization)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, nil, &StatusError{method, endpoint, res.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > limit {
		return nil, nil, &SizeError{method, endpoint, limit}
	}
	return data, res.Header, nil
}
