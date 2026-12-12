package gitea

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"pr-agent-go/internal/httpapi"
)

const (
	jsonLimit = 4 << 20
	pageSize  = 50
	maxPages  = 200
)

var (
	namePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
	prNumber    = regexp.MustCompile(`^[1-9][0-9]*$`)
	commitID    = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
)

type Target struct {
	Owner, Repo string
	Number      int64
}

func ValidCommitID(value string) bool { return commitID.MatchString(value) }

func TargetFromRepository(repo string, number int64) (Target, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || !validName(owner) || !validName(name) || number < 1 {
		return Target{}, fmt.Errorf("invalid Gitea repository or issue number")
	}
	return Target{Owner: owner, Repo: name, Number: number}, nil
}

func ParseTarget(raw, collection string, origins ...*url.URL) (Target, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery {
		return Target{}, fmt.Errorf("invalid Gitea PR URL")
	}
	for _, origin := range origins {
		if u.Scheme != origin.Scheme || !strings.EqualFold(u.Host, origin.Host) {
			continue
		}
		relative, ok := strings.CutPrefix(u.Path, origin.Path+"/")
		if !ok {
			continue
		}
		relative = strings.TrimSuffix(relative, "/")
		resource := strings.Split(relative, "/")
		if rest, api := strings.CutPrefix(relative, "api/v1/repos/"); api {
			resource = strings.Split(rest, "/")
		}
		if len(resource) != 4 || resource[2] != collection || !prNumber.MatchString(resource[3]) {
			continue
		}
		owner, repo := resource[0], resource[1]
		if !validName(owner) || !validName(repo) {
			continue
		}
		number, err := strconv.ParseInt(resource[3], 10, 64)
		if err == nil {
			return Target{Owner: owner, Repo: repo, Number: number}, nil
		}
	}
	return Target{}, fmt.Errorf("Gitea URL must match GITEA_URL or GITEA_WEB_URL and identify a resource under %s", collection)
}

func validName(s string) bool {
	return s != "." && s != ".." && namePattern.MatchString(s)
}

type Client struct {
	API    httpapi.Client
	Target Target
}

type Revision struct {
	SHA        string `json:"sha"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

type Pull struct {
	Number    int64    `json:"number"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	State     string   `json:"state"`
	Head      Revision `json:"head"`
	Base      Revision `json:"base"`
	MergeBase string   `json:"merge_base"`
}

func (p Pull) SameRevision(other Pull) bool {
	return p.Head == other.Head && p.Base == other.Base && p.MergeBase == other.MergeBase
}

type user struct {
	ID int64 `json:"id"`
}

type comment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User user   `json:"user"`
}

func (c Client) repoPath() string {
	return "/api/v1/repos/" + c.Target.Owner + "/" + c.Target.Repo
}

func (c Client) pullPath() string {
	return c.repoPath() + "/pulls/" + strconv.FormatInt(c.Target.Number, 10)
}

func (c Client) Pull(ctx context.Context) (Pull, error) {
	p, err := getJSON[Pull](ctx, c.API, c.pullPath(), nil)
	if err == nil && (p.Number != c.Target.Number || !ValidCommitID(p.Head.SHA) ||
		!ValidCommitID(p.Base.SHA) || (p.MergeBase != "" && !ValidCommitID(p.MergeBase)) ||
		(p.State != "open" && p.State != "closed")) {
		return Pull{}, fmt.Errorf("Gitea returned invalid pull request metadata")
	}
	return p, err
}

func (c Client) Diff(ctx context.Context, maxBytes int64) (string, error) {
	body, _, err := c.API.Do(ctx, http.MethodGet, c.pullPath()+".diff", nil, nil, maxBytes)
	return string(body), err
}

type ChangedFile struct {
	Name      string `json:"filename"`
	Status    string `json:"status"`
	Additions *int   `json:"additions"`
	Deletions *int   `json:"deletions"`
}

func (c Client) Files(ctx context.Context) ([]ChangedFile, error) {
	var files []ChangedFile
	indices := make(map[string]int)
	err := listPages(ctx, c.API, c.pullPath()+"/files", func(batch []ChangedFile) (bool, error) {
		for _, f := range batch {
			if f.Name == "" {
				return false, fmt.Errorf("Gitea returned a missing changed file name")
			}
			if index, exists := indices[f.Name]; exists {
				prior := &files[index]
				if !(prior.Status == "added" && removedStatus(f.Status)) &&
					!(f.Status == "added" && removedStatus(prior.Status)) {
					return false, fmt.Errorf("Gitea returned a duplicate changed file %q", f.Name)
				}
				// A type change can be reported as a separate addition and removal.
				prior.Status = "modified"
				prior.Additions = sumStat(prior.Additions, f.Additions)
				prior.Deletions = sumStat(prior.Deletions, f.Deletions)
			} else {
				indices[f.Name] = len(files)
				files = append(files, f)
			}
		}
		return true, nil
	})
	return files, err
}

func removedStatus(status string) bool {
	return status == "removed" || status == "deleted"
}

func sumStat(left, right *int) *int {
	if left == nil || right == nil {
		return nil
	}
	value := *left + *right
	return &value
}

func (c Client) UpdateDescription(ctx context.Context, title, body string) error {
	if len(body) > 64_000 {
		return fmt.Errorf("generated Gitea content exceeds 64000 bytes")
	}
	input := map[string]string{"body": body}
	if title != "" {
		input["title"] = title
	}
	_, _, err := c.API.Do(ctx, http.MethodPatch, c.pullPath(), nil, input, jsonLimit)
	return err
}

func (c Client) authenticatedUser(ctx context.Context) (user, error) {
	bot, err := getJSON[user](ctx, c.API, "/api/v1/user", nil)
	if err == nil && bot.ID <= 0 {
		err = fmt.Errorf("Gitea did not return the authenticated user ID")
	}
	return bot, err
}

func (c Client) issuePath() string {
	return c.repoPath() + "/issues/" + strconv.FormatInt(c.Target.Number, 10)
}

func (c Client) findComment(ctx context.Context, marker string) (comment, error) {
	bot, err := c.authenticatedUser(ctx)
	if err != nil {
		return comment{}, err
	}
	var existing comment
	err = listPages(ctx, c.API, c.issuePath()+"/comments", func(comments []comment) (bool, error) {
		for _, item := range comments {
			firstLine, _, _ := strings.Cut(item.Body, "\n")
			if item.User.ID == bot.ID && item.ID > 0 && strings.TrimSuffix(firstLine, "\r") == marker {
				existing = item
				return false, nil
			}
		}
		return true, nil
	})
	return existing, err
}

func (c Client) ManagedComment(ctx context.Context, marker string) (string, error) {
	item, err := c.findComment(ctx, marker)
	return item.Body, err
}

func (c Client) UpsertComment(ctx context.Context, marker, content string, check func() error) error {
	existing, err := c.findComment(ctx, marker)
	if err != nil {
		return err
	}

	body := marker + "\n\n" + content
	if err := check(); err != nil {
		return err
	}
	if existing.ID == 0 {
		return c.writeBody(ctx, http.MethodPost, c.issuePath()+"/comments", body)
	}
	if existing.Body == body {
		return nil
	}
	endpoint := c.repoPath() + "/issues/comments/" + strconv.FormatInt(existing.ID, 10)
	return c.writeBody(ctx, http.MethodPatch, endpoint, body)
}

func (c Client) writeBody(ctx context.Context, method, endpoint, body string) error {
	if len(body) > 64_000 {
		return fmt.Errorf("generated Gitea content exceeds 64000 bytes")
	}
	_, _, err := c.API.Do(ctx, method, endpoint, nil, map[string]string{"body": body}, jsonLimit)
	return err
}

func getJSON[T any](ctx context.Context, c httpapi.Client, endpoint string, query url.Values) (T, error) {
	var value T
	body, _, err := c.Do(ctx, http.MethodGet, endpoint, query, nil, jsonLimit)
	if err == nil {
		if err = json.Unmarshal(body, &value); err != nil {
			err = fmt.Errorf("invalid Gitea JSON for %s: %w", endpoint, err)
		}
	}
	return value, err
}

func listPages[T any](ctx context.Context, c httpapi.Client, endpoint string, visit func([]T) (bool, error)) error {
	count, total := 0, -1
	for page := 1; page <= maxPages; page++ {
		query := url.Values{"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(pageSize)}}
		body, headers, err := c.Do(ctx, http.MethodGet, endpoint, query, nil, jsonLimit)
		if err != nil {
			return err
		}
		if rawTotal := headers.Get("X-Total-Count"); rawTotal != "" {
			advertised, err := strconv.Atoi(rawTotal)
			if err != nil || advertised < 0 || (total >= 0 && advertised != total) {
				return fmt.Errorf("invalid or changed Gitea pagination count for %s", endpoint)
			}
			total = advertised
		}
		var items []T
		if err := json.Unmarshal(body, &items); err != nil {
			return fmt.Errorf("invalid Gitea list for %s: %w", endpoint, err)
		}
		if items == nil && count != total {
			return fmt.Errorf("unexpected null Gitea list for %s", endpoint)
		}
		count += len(items)
		if total >= 0 && (count > total || (len(items) == 0 && count < total)) {
			return fmt.Errorf("incomplete Gitea list for %s", endpoint)
		}
		keepGoing, err := visit(items)
		if err != nil || !keepGoing {
			return err
		}
		if len(items) == 0 || count == total {
			return nil
		}
	}
	return fmt.Errorf("Gitea list for %s exceeded %d pages", endpoint, maxPages)
}
