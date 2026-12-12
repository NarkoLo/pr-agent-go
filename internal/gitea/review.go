package gitea

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

type InlineComment struct {
	Path        string `json:"path"`
	NewPosition int    `json:"new_position"`
	OldPosition int    `json:"old_position"`
	Body        string `json:"body"`
}

type pullReview struct {
	User  user   `json:"user"`
	State string `json:"state"`
	Body  string `json:"body"`
}

const inlineMarker = "<!-- pr-agent-go:inline:"

func (c Client) PublishInlineReview(ctx context.Context, command, commit string, findings []InlineComment, check func() error) error {
	if len(findings) == 0 {
		return nil
	}
	bot, err := c.authenticatedUser(ctx)
	if err != nil {
		return err
	}

	endpoint := c.pullPath() + "/reviews"
	seen := make(map[string]bool)
	if err := listPages(ctx, c.API, endpoint, func(reviews []pullReview) (bool, error) {
		for _, review := range reviews {
			if review.User.ID != bot.ID || review.State != "COMMENT" {
				continue
			}
			for line := range strings.SplitSeq(review.Body, "\n") {
				if strings.HasPrefix(line, inlineMarker) {
					seen[strings.TrimSpace(line)] = true
				}
			}
		}
		return true, nil
	}); err != nil {
		return err
	}

	body := new(strings.Builder)
	body.WriteString("PR Agent · Inline findings\n\n")
	comments := make([]InlineComment, 0, len(findings))
	anchors := make(map[string]int)
	for _, finding := range findings {
		if finding.Path == "" || finding.OldPosition != 0 || finding.NewPosition <= 0 || len(finding.Body) > 64000 {
			return fmt.Errorf("invalid inline review comment")
		}
		digest := sha256.Sum256([]byte(command + "\x00" + commit + "\x00" + finding.Path + "\x00" +
			strconv.Itoa(finding.NewPosition)))
		marker := fmt.Sprintf("%s%x -->", inlineMarker, digest)
		if i, ok := anchors[marker]; ok {
			if comments[i].Body != finding.Body {
				comments[i].Body += "\n\n" + finding.Body
				if len(comments[i].Body) > 64000 {
					return fmt.Errorf("combined inline comment exceeds 64000 bytes")
				}
			}
			continue
		}
		if !seen[marker] {
			anchors[marker] = len(comments)
			fmt.Fprintln(body, marker)
			comments = append(comments, finding)
		}
	}
	if len(comments) == 0 {
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	input := struct {
		Commit   string          `json:"commit_id"`
		Event    string          `json:"event"`
		Body     string          `json:"body"`
		Comments []InlineComment `json:"comments"`
	}{commit, "COMMENT", strings.TrimRight(body.String(), "\n"), comments}
	_, _, err = c.API.Do(ctx, http.MethodPost, endpoint, nil, input, jsonLimit)
	return err
}
