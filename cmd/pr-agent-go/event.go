package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"pr-agent-go/internal/gitea"
	"pr-agent-go/internal/httpapi"
)

const webhookLimit = 2 << 20

type webhookPayload struct {
	Action string
	Pull   struct {
		Number int64
		Head   gitea.Revision
	} `json:"pull_request"`
	Issue struct {
		Number int64
		Pull   *struct{} `json:"pull_request"`
	}
	Repository struct {
		Name string `json:"full_name"`
	}
	Comment struct{ Body string }
	Sender  struct{ Login string }
}

func runEvent(ctx context.Context, args []string, env func(string) string, out, stderr io.Writer, transport http.RoundTripper) error {
	fs := flag.NewFlagSet("event", flag.ContinueOnError)
	fs.SetOutput(stderr)
	event := fs.String("event", env("GITEA_WEBHOOK_EVENT"), "Gitea event header")
	file := fs.String("payload", "-", "Path to exact request body, or - for stdin")
	onSync := fs.Bool("review-on-sync", false, "Run an incremental review on synchronized events")
	openedOnly := fs.Bool("opened-only", false, "Run only review for pull_request opened")
	testBytes := fs.Int64("test-context-bytes", defaultTestContextBytes, "Maximum bytes of nearby tests in opened-only mode")
	failOnFindings := fs.Bool("fail-on-findings", false, "Return exit code 3 after reporting review findings")
	dry := fs.Bool("dry-run", false, "Generate results without writing to Gitea")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *event == "" {
		return fmt.Errorf("event requires a Gitea event name")
	}
	if *openedOnly && *onSync {
		return fmt.Errorf("opened-only cannot be combined with review-on-sync")
	}
	if err := validateTestContextBudget(*testBytes); err != nil {
		return err
	}
	var reader io.Reader = os.Stdin
	if *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		reader = f
	}
	body, err := io.ReadAll(io.LimitReader(reader, webhookLimit+1))
	if err != nil {
		return err
	}
	commands, err := eventCommands(body, *event, env, eventMode{onSync: *onSync, openedOnly: *openedOnly})
	if err != nil {
		return err
	}
	if len(commands) == 0 {
		_, err := fmt.Fprintln(out, "Gitea event does not trigger a command.")
		return err
	}
	for _, cmd := range commands {
		if cmd[0] == "review" {
			if *openedOnly {
				cmd = append(cmd, "--test-context-bytes="+strconv.FormatInt(*testBytes, 10))
			}
			if *failOnFindings {
				cmd = append(cmd, "--fail-on-findings")
			}
		}
		if *dry {
			cmd = append(cmd, "--dry-run")
		}
		if err := run(ctx, cmd, env, out, stderr, transport); err != nil {
			return err
		}
	}
	return nil
}

type eventMode struct {
	onSync, openedOnly bool
}

func eventCommands(body []byte, event string, env func(string) string, mode eventMode) ([][]string, error) {
	secret := env("GITEA_WEBHOOK_SECRET")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	signature, err := hex.DecodeString(env("GITEA_WEBHOOK_SIGNATURE"))
	if len(body) > webhookLimit || secret == "" || err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, fmt.Errorf("Gitea webhook signature or payload is invalid")
	}
	var payload webhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode Gitea event: %w", err)
	}
	if mode.openedOnly && (event != "pull_request" || payload.Action != "opened") {
		return nil, nil
	}
	allowedRepo := strings.TrimSpace(env("GITEA_REPO"))
	if allowedRepo != "" && !strings.EqualFold(allowedRepo, payload.Repository.Name) {
		return nil, fmt.Errorf("Gitea event does not belong to GITEA_REPO")
	}
	var command, question, lineTarget string
	var number int64
	var automated bool
	isPR := true
	switch event {
	case "pull_request", "pull_request_sync":
		if payload.Action != "opened" && payload.Action != "reopened" && (payload.Action != "synchronized" || !mode.onSync) {
			return nil, nil
		}
		automated, number = true, payload.Pull.Number
		if !gitea.ValidCommitID(payload.Pull.Head.SHA) {
			return nil, fmt.Errorf("Gitea pull request event has no valid head SHA")
		}
	case "issue_comment", "pull_request_comment":
		if payload.Action != "created" || !allowedCommenter(env("GITEA_COMMAND_USERS"), payload.Sender.Login) {
			return nil, nil
		}
		raw, argument, _ := strings.Cut(strings.TrimSpace(payload.Comment.Body), " ")
		if !strings.HasPrefix(raw, "/") {
			return nil, nil
		}
		command = normalizeCommand(raw)
		isPR = payload.Issue.Pull != nil || event == "pull_request_comment"
		number = payload.Issue.Number
		if payload.Pull.Number > 0 {
			number, isPR = payload.Pull.Number, true
		}
		switch command {
		case "review", "describe", "generate_labels", "update_changelog", "add_docs":
			if !isPR || strings.TrimSpace(argument) != "" {
				return nil, nil
			}
		case "ask":
			if !isPR {
				return nil, nil
			}
			question = argument
		case "ask_line":
			if !isPR {
				return nil, nil
			}
			lineTarget, question, _ = strings.Cut(strings.TrimSpace(argument), " ")
		case "similar_issue":
			if isPR || strings.TrimSpace(argument) != "" {
				return nil, nil
			}
		default:
			return nil, nil
		}
	default:
		return nil, nil
	}
	base, err := httpapi.ParseBase(env("GITEA_URL"))
	if err != nil {
		return nil, fmt.Errorf("GITEA_URL: %w", err)
	}
	resource := "pulls"
	flagName := "--pr-url"
	if !isPR {
		resource, flagName = "issues", "--issue-url"
	}
	target, err := gitea.TargetFromRepository(payload.Repository.Name, number)
	if err != nil {
		return nil, err
	}
	base.Path += "/" + target.Owner + "/" + target.Repo + "/" + resource + "/" + strconv.FormatInt(number, 10)
	if automated {
		if mode.openedOnly {
			return [][]string{{"review", flagName + "=" + base.String(), "--expected-head=" + payload.Pull.Head.SHA}}, nil
		}
		fromEnv := env("GITEA_PR_COMMANDS")
		if payload.Action == "synchronized" {
			fromEnv = env("GITEA_PUSH_COMMANDS")
		}
		if fromEnv == "" {
			fromEnv = "review"
		}
		commands, err := configuredCommands(fromEnv)
		if err != nil {
			return nil, err
		}
		invocations := make([][]string, 0, len(commands))
		for _, command := range commands {
			argv := []string{command, flagName + "=" + base.String(), "--expected-head=" + payload.Pull.Head.SHA}
			if payload.Action == "synchronized" && command == "review" {
				argv = append(argv, "--incremental")
			}
			invocations = append(invocations, argv)
		}
		return invocations, nil
	}
	cmd := []string{command, flagName + "=" + base.String()}
	switch command {
	case "ask", "ask_line":
		if command == "ask_line" {
			cmd = append(cmd, "--location="+lineTarget)
		}
		cmd = append(cmd, "--question="+question)
	case "review":
		if payload.Pull.Head.SHA != "" {
			cmd = append(cmd, "--expected-head="+payload.Pull.Head.SHA)
		}
	}
	return [][]string{cmd}, nil
}

func configuredCommands(raw string) ([]string, error) {
	var result []string
	seen := make(map[string]bool)
	for command := range strings.SplitSeq(raw, ",") {
		command = normalizeCommand(strings.TrimSpace(command))
		switch command {
		case "review", "describe", "add_docs", "generate_labels", "update_changelog":
		case "":
			continue
		default:
			return nil, fmt.Errorf("invalid automatic Gitea command %q", command)
		}
		if !seen[command] {
			seen[command] = true
			result = append(result, command)
		}
	}
	return result, nil
}

func allowedCommenter(list, login string) bool {
	for item := range strings.SplitSeq(list, ",") {
		if login != "" && strings.EqualFold(strings.TrimSpace(item), login) {
			return true
		}
	}
	return false
}
