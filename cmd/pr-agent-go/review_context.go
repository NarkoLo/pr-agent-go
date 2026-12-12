package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"pr-agent-go/internal/diff"
	"pr-agent-go/internal/gitea"
)

const (
	reviewMarker  = "<!-- pr-agent-go:review -->"
	statePrefix   = "<!-- pr-agent-go:review-state:v1:"
	stateMaxBytes = 16 << 10
)

type sourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func sourceContext(ctx context.Context, repo gitea.Client, head gitea.Revision, files []gitea.ChangedFile, patch diff.Patch, budget int64) ([]sourceFile, error) {
	var contextFiles []sourceFile
	requests := 0
	for _, file := range files {
		ext := path.Ext(file.Name)
		if budget == 0 || requests == 12 {
			break
		}
		additions, _, _ := patch.FileStats(file.Name)
		if (ext != ".go" && ext != ".java") || additions == 0 {
			continue
		}
		requests++
		text, err := repo.File(ctx, head, file.Name, min(budget, 16<<10))
		if err != nil {
			return nil, fmt.Errorf("read %q at PR head: %w", file.Name, err)
		}
		if len(text) > 0 {
			contextFiles = append(contextFiles, sourceFile{Path: file.Name, Content: text})
			budget -= int64(len(text))
		}
	}
	return contextFiles, nil
}

type reviewState struct {
	Policy   string            `json:"p"`
	Files    map[string]string `json:"d"`
	Findings []finding         `json:"f,omitempty"`
}

func getReviewState(body string) reviewState {
	const tail = " -->"
	for line := range strings.SplitSeq(body, "\n") {
		val, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), statePrefix)
		if !ok || len(val) > stateMaxBytes {
			continue
		}
		val, ok = strings.CutSuffix(val, tail)
		if !ok {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(val)
		if err != nil {
			continue
		}
		var state reviewState
		if json.Unmarshal(raw, &state) == nil {
			return state
		}
	}
	return reviewState{}
}

func (s reviewState) appendTo(body string) string {
	data, err := json.Marshal(s)
	if err != nil || base64.RawURLEncoding.EncodedLen(len(data)) > stateMaxBytes {
		return body
	}
	marker := statePrefix + base64.RawURLEncoding.EncodeToString(data) + " -->"
	if len(body)+len(marker)+len(reviewMarker)+4 > 64_000 {
		return body
	}
	return body + "\n\n" + marker
}

func reviewScope(ctx context.Context, repo gitea.Client, opts options, pr gitea.Pull, model, prompt, userDescription string,
	files []gitea.ChangedFile, patch diff.Patch) (reviewState, []gitea.ChangedFile, []finding, bool, error) {
	policy := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d\x00%t\x00%t\x00%s\x00%s",
		pr.Base.SHA, pr.MergeBase, model, prompt, opts.contextBytes, opts.inline, opts.commitContext, pr.Title, userDescription)
	next := reviewState{
		Policy: fmt.Sprintf("%x", sha256.Sum256([]byte(policy))),
		Files:  make(map[string]string, len(files)),
	}
	for _, f := range files {
		next.Files[f.Name] = fmt.Sprintf("%x", sha256.Sum256([]byte(patch.FileDiff(f.Name))))
	}
	if !opts.incremental {
		return next, files, nil, false, nil
	}
	body, err := repo.ManagedComment(ctx, reviewMarker)
	if err != nil {
		return next, nil, nil, false, fmt.Errorf("read previous review: %w", err)
	}
	prior := getReviewState(body)
	if prior.Policy != next.Policy || prior.Files == nil {
		return next, files, nil, false, nil
	}
	var changed []gitea.ChangedFile
	for _, f := range files {
		if next.Files[f.Name] != prior.Files[f.Name] {
			changed = append(changed, f)
		}
	}
	var kept []finding
	for _, f := range prior.Findings {
		if next.Files[f.Path] != "" && next.Files[f.Path] == prior.Files[f.Path] && patch.HasAddedLine(f.Path, f.Line) {
			kept = append(kept, f)
		}
	}
	return next, changed, kept, true, nil
}

func selectedDiff(files []gitea.ChangedFile, patch diff.Patch) string {
	var out strings.Builder
	for _, f := range files {
		out.WriteString(patch.FileDiff(f.Name))
	}
	return out.String()
}

func combineFindings(current, kept []finding) []finding {
	combined := slices.Concat(current, kept)
	if len(combined) > 24 {
		combined = combined[:24]
	}
	return combined
}
