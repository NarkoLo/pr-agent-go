package gitea

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

type Label struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (c Client) RepositoryLabels(ctx context.Context) ([]Label, error) {
	var labels []Label
	err := listPages(ctx, c.API, c.repoPath()+"/labels", func(batch []Label) (bool, error) {
		for _, label := range batch {
			if label.ID <= 0 || label.Name == "" {
				return false, fmt.Errorf("invalid Gitea repository label")
			}
		}
		labels = append(labels, batch...)
		return true, nil
	})
	return labels, err
}

func (c Client) AddLabels(ctx context.Context, selected []Label, check func() error) error {
	if len(selected) == 0 {
		return nil
	}
	endpoint := c.issuePath() + "/labels"
	current, err := getJSON[[]Label](ctx, c.API, endpoint, nil)
	if err != nil {
		return err
	}
	exists := make(map[int64]bool, len(current))
	for _, label := range current {
		exists[label.ID] = true
	}
	var missing []int64
	for _, label := range selected {
		if !exists[label.ID] {
			missing = append(missing, label.ID)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	_, _, err = c.API.Do(ctx, http.MethodPost, endpoint, nil, map[string][]int64{"labels": missing}, jsonLimit)
	return err
}

type Issue struct {
	Number int64     `json:"number"`
	Title  string    `json:"title"`
	Body   string    `json:"body"`
	Pull   *struct{} `json:"pull_request,omitempty"`
}

func (c Client) Issue(ctx context.Context) (Issue, error) {
	issue, err := getJSON[Issue](ctx, c.API, c.issuePath(), nil)
	if err == nil && (issue.Number != c.Target.Number || issue.Pull != nil) {
		err = fmt.Errorf("target is not a Gitea issue")
	}
	return issue, err
}

func (c Client) RecentIssues(ctx context.Context) ([]Issue, error) {
	query := url.Values{"state": {"all"}, "type": {"issues"}, "page": {"1"}, "limit": {"50"}, "sort": {"recentupdate"}}
	return getJSON[[]Issue](ctx, c.API, c.repoPath()+"/issues", query)
}
