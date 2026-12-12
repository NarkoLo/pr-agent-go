package gitea

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"unicode/utf8"

	"pr-agent-go/internal/httpapi"
)

// File reads one regular UTF-8 text file at an immutable revision. Missing,
// oversized, and non-text files provide no additional review context.
func (c Client) File(ctx context.Context, from Revision, name string, limit int64) (string, error) {
	return c.file(ctx, from, name, limit, false)
}

func (c Client) RepositorySettings(ctx context.Context, base Revision) (string, error) {
	return c.file(ctx, base, ".pr_agent.toml", 32<<10, true)
}

func (c Client) file(ctx context.Context, from Revision, name string, limit int64, strict bool) (string, error) {
	if name == "." {
		return "", fmt.Errorf("invalid file path")
	}
	endpoint, err := c.contentsPath(from, name)
	if err != nil {
		return "", err
	}
	query := url.Values{"ref": {from.SHA}}
	data, _, err := c.API.Do(ctx, http.MethodGet, endpoint, query, nil, limit*2+8192)
	if err != nil {
		var status *httpapi.StatusError
		var size *httpapi.SizeError
		if (errors.As(err, &status) && (status.Code == 404 || (!strict && status.Code == 403))) ||
			(!strict && errors.As(err, &size)) {
			return "", nil
		}
		return "", err
	}
	var file struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		Size     int64  `json:"size"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		if !strict && len(data) > 0 && data[0] == '[' {
			return "", nil // The contents API returns a list for directories.
		}
		return "", fmt.Errorf("decode Gitea file content: %w", err)
	}
	if file.Type != "file" || file.Encoding != "base64" || file.Size > limit {
		if strict {
			return "", fmt.Errorf("Gitea repository settings must be a regular text file of at most %d bytes", limit)
		}
		return "", nil
	}
	content, err := base64.StdEncoding.DecodeString(file.Content)
	if err != nil {
		return "", fmt.Errorf("decode Gitea base64 file content: %w", err)
	}
	if int64(len(content)) > limit || !utf8.Valid(content) || strings.ContainsRune(string(content), 0) {
		if strict {
			return "", fmt.Errorf("invalid UTF-8 or oversized Gitea repository settings")
		}
		return "", nil
	}
	return string(content), nil
}

// ListFiles lists the regular, immediate children of one directory at the given commit.
func (c Client) ListFiles(ctx context.Context, from Revision, dir string) ([]string, error) {
	endpoint, err := c.contentsPath(from, dir)
	if err != nil {
		return nil, err
	}
	query := url.Values{"ref": {from.SHA}}
	data, _, err := c.API.Do(ctx, http.MethodGet, endpoint, query, nil, 256<<10)
	if err != nil {
		var status *httpapi.StatusError
		var size *httpapi.SizeError
		if errors.As(err, &size) || (errors.As(err, &status) && (status.Code == 403 || status.Code == 404)) {
			return nil, nil
		}
		return nil, err
	}
	var entries []struct {
		Type string `json:"type"`
		Name string `json:"name"`
		Path string `json:"path"`
	}
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decode Gitea directory contents for %q: %w", dir, err)
	}
	var names []string
	for _, entry := range entries {
		if entry.Type != "file" || !validContentPath(entry.Name) || strings.ContainsRune(entry.Name, '/') {
			continue
		}
		name := path.Join(dir, entry.Name)
		if entry.Path == name {
			names = append(names, name)
		}
	}
	return names, nil
}

func validContentPath(name string) bool {
	return name != "" && name != "." && name != ".." && path.Clean(name) == name &&
		!strings.HasPrefix(name, "/") && !strings.HasPrefix(name, "../") && !strings.ContainsAny(name, "\x00\r\n\\")
}

func (c Client) contentsPath(from Revision, name string) (string, error) {
	if !ValidCommitID(from.SHA) || (name != "." && !validContentPath(name)) {
		return "", fmt.Errorf("invalid file path or revision")
	}
	repo := c.repoPath()
	if from.Repository.FullName != "" {
		owner, repoName, ok := strings.Cut(from.Repository.FullName, "/")
		if !ok || !validName(owner) || !validName(repoName) {
			return "", fmt.Errorf("invalid Gitea source repository name")
		}
		repo = "/api/v1/repos/" + owner + "/" + repoName
	}
	if name == "." {
		return repo + "/contents", nil
	}
	return repo + "/contents/" + name, nil
}

// CommitMessages supplies a bounded sample from the PR commit list.
func (c Client) CommitMessages(ctx context.Context) ([]string, error) {
	type entry struct {
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	commits, err := getJSON[[]entry](ctx, c.API, c.pullPath()+"/commits", url.Values{"page": {"1"}, "limit": {"12"}})
	if err != nil {
		return nil, err
	}
	var messages []string
	for _, item := range commits[:min(len(commits), 12)] {
		if msg := strings.TrimSpace(item.Commit.Message); msg != "" {
			messages = append(messages, msg)
		}
	}
	return messages, nil
}
