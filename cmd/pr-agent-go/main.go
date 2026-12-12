package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"pr-agent-go/internal/gitea"
	"pr-agent-go/internal/httpapi"
	"pr-agent-go/internal/openai"
)

const (
	defaultDiffLimit = 128 << 10
	hardDiffLimit    = 4 << 20
)

var version = "dev"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, nil); err != nil {
		fmt.Fprintln(os.Stderr, "pr-agent-go:", err)
		if errors.Is(err, errReviewFindings) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

type options struct {
	command, question, prURL, expectedHead string
	location, lineSide, changelogPath      string
	dryRun, updateDescription, inline      bool
	updateTitle, commitContext             bool
	incremental, failOnFindings            bool
	repoSettings                           bool
	contextBytes, testContextBytes         int64
	maxDiffBytes                           int64
	timeout                                time.Duration
}

func normalizeCommand(command string) string {
	switch command = strings.ToLower(strings.TrimPrefix(command, "/")); command {
	case "review_pr", "improve", "improve_code":
		return "review"
	case "describe_pr":
		return "describe"
	case "ask_question":
		return "ask"
	case "settings":
		return "config"
	default:
		return command
	}
}

func run(ctx context.Context, args []string, env func(string) string, stdout, stderr io.Writer, transport http.RoundTripper) error {
	printUsage := func() {
		fmt.Fprintln(stdout, "Usage: pr-agent-go <review|describe|ask|ask_line|generate_labels|add_docs|update_changelog|similar_issue|event|config> [flags]")
		fmt.Fprintln(stdout, "Run 'pr-agent-go <command> --help' for command options.")
	}
	if len(args) == 0 {
		printUsage()
		return fmt.Errorf("a command is required")
	}
	switch args[0] {
	case "help", "-h", "--help":
		printUsage()
		return nil
	case "version", "--version":
		_, err := fmt.Fprintln(stdout, version)
		return err
	}

	opts := options{command: normalizeCommand(args[0])}
	switch opts.command {
	case "event":
		return runEvent(ctx, args[1:], env, stdout, stderr, transport)
	case "review", "describe", "ask", "ask_line", "generate_labels", "update_changelog", "add_docs", "similar_issue", "config":
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
	fs := flag.NewFlagSet(opts.command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	if opts.command == "similar_issue" {
		fs.StringVar(&opts.prURL, "issue-url", "", "Gitea issue URL")
	} else {
		fs.StringVar(&opts.prURL, "pr-url", env("CHANGE_URL"), "Gitea pull request URL (defaults to CHANGE_URL)")
	}
	fs.StringVar(&opts.expectedHead, "expected-head", "", "Require this PR head commit ID")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "Print the result without writing to Gitea")
	fs.BoolVar(&opts.repoSettings, "repo-settings", true, "Apply supported settings from .pr_agent.toml at the base commit")
	fs.Int64Var(&opts.maxDiffBytes, "max-diff-bytes", defaultDiffLimit, "Maximum diff size in bytes")
	fs.DurationVar(&opts.timeout, "timeout", 3*time.Minute, "Total time allowed for the run")
	if opts.command != "similar_issue" && opts.command != "config" {
		fs.BoolVar(&opts.commitContext, "commit-context", false, "Include a bounded sample of PR commit messages")
	}
	if opts.command == "ask" || opts.command == "ask_line" {
		fs.StringVar(&opts.question, "question", "", "Question about the pull request")
	}
	if opts.command == "ask_line" {
		fs.StringVar(&opts.location, "location", "", "Changed file and line or range, e.g. file.go:20-22")
		fs.StringVar(&opts.lineSide, "side", "new", "Side of the diff for the location (new or old)")
	}
	if opts.command == "update_changelog" {
		fs.StringVar(&opts.changelogPath, "changelog", "CHANGELOG.md", "Path to the changelog in the base commit")
	}
	if opts.command == "review" || opts.command == "add_docs" {
		fs.BoolVar(&opts.inline, "inline", true, "Publish findings as native Gitea inline comments")
		if opts.command == "review" {
			fs.BoolVar(&opts.incremental, "incremental", false, "Review files changed since the last managed review")
			fs.Int64Var(&opts.testContextBytes, "test-context-bytes", 0, "Maximum bytes of nearby tests (0 disables)")
			fs.BoolVar(&opts.failOnFindings, "fail-on-findings", false, "Return exit code 3 after reporting findings")
		}
		fs.Int64Var(&opts.contextBytes, "context-bytes", 64<<10, "Maximum extra Go and Java source context in bytes (0 disables)")
	}
	if opts.command == "describe" {
		fs.BoolVar(&opts.updateDescription, "update-description", false, "Write a managed block to the PR description")
		fs.BoolVar(&opts.updateTitle, "update-title", false, "Generate a new title when updating the description")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	opts.question = strings.TrimSpace(opts.question)
	if opts.command == "ask_line" && opts.lineSide != "new" && opts.lineSide != "old" {
		return fmt.Errorf("side must be new or old")
	}
	if opts.updateTitle && !opts.updateDescription {
		return fmt.Errorf("update-title requires update-description")
	}
	if fs.NArg() != 0 || ((opts.command == "ask" || opts.command == "ask_line") && opts.question == "") || len(opts.question) > 8192 {
		return fmt.Errorf("use the documented flags and provide an ask question of 1 to 8192 bytes")
	}
	if opts.maxDiffBytes < 1 || opts.maxDiffBytes > hardDiffLimit || opts.timeout <= 0 {
		return fmt.Errorf("max-diff-bytes must be between 1 and %d and timeout must be positive", hardDiffLimit)
	}
	if opts.contextBytes < 0 || opts.contextBytes > 256<<10 {
		return fmt.Errorf("context-bytes must be between 0 and 262144")
	}
	if err := validateTestContextBudget(opts.testContextBytes); err != nil {
		return err
	}
	if opts.expectedHead != "" && !gitea.ValidCommitID(opts.expectedHead) {
		return fmt.Errorf("expected-head must be a full lowercase Git commit ID")
	}

	model := strings.TrimSpace(env("OPENAI_MODEL"))
	if opts.command == "config" && opts.prURL == "" {
		return printConfig(stdout, opts, model, repoSettings{})
	}

	giteaBase, err := httpapi.ParseBase(env("GITEA_URL"))
	if err != nil {
		return fmt.Errorf("GITEA_URL: %w", err)
	}
	origins := []*url.URL{giteaBase}
	if raw := env("GITEA_WEB_URL"); raw != "" {
		web, err := httpapi.ParseBase(raw)
		if err != nil {
			return fmt.Errorf("GITEA_WEB_URL: %w", err)
		}
		origins = append(origins, web)
	}
	collection := "pulls"
	if opts.command == "similar_issue" {
		collection = "issues"
	}
	target, err := gitea.ParseTarget(opts.prURL, collection, origins...)
	if err != nil {
		return err
	}

	token := env("GITEA_TOKEN")
	if token == "" {
		return fmt.Errorf("GITEA_TOKEN is required")
	}

	socketDir := env("PR_AGENT_SOCKET_DIR")
	if env("PR_AGENT_REQUIRE_SOCKETS") == "1" && socketDir == "" {
		return fmt.Errorf("isolated deployment requires PR_AGENT_SOCKET_DIR")
	}
	if socketDir != "" && !filepath.IsAbs(socketDir) {
		return fmt.Errorf("PR_AGENT_SOCKET_DIR must be an absolute directory")
	}
	giteaHTTP := httpapi.NewHTTPClient(giteaBase, relaySocket(socketDir, "gitea"), transport)
	repo := gitea.Client{API: httpapi.Client{HTTP: giteaHTTP, Base: giteaBase, Authorization: "token " + token}, Target: target}

	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	if opts.command == "config" {
		var profile repoSettings
		if opts.repoSettings {
			pull, err := repo.Pull(ctx)
			if err != nil {
				return err
			}
			content, err := repo.RepositorySettings(ctx, pull.Base)
			if err != nil {
				return err
			}
			profile, err = readRepoSettings(content)
			if err != nil {
				return err
			}
		}
		return printConfig(stdout, opts, model, profile)
	}
	key := env("OPENAI_API_KEY")
	if model == "" || key == "" {
		return fmt.Errorf("OPENAI_MODEL and OPENAI_API_KEY are required")
	}

	modelBase, err := httpapi.ParseBase(env("OPENAI_BASE_URL"))
	if err != nil {
		return fmt.Errorf("OPENAI_BASE_URL: %w", err)
	}
	modelHTTP := httpapi.NewHTTPClient(modelBase, relaySocket(socketDir, "llm"), transport)
	llm := openai.Client{API: httpapi.Client{HTTP: modelHTTP, Base: modelBase, Authorization: "Bearer " + key}, Model: model}

	if opts.command == "similar_issue" {
		return similarIssues(ctx, repo, llm, opts, stdout)
	}
	return execute(ctx, repo, llm, opts, stdout)
}

func relaySocket(dir, service string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, service+".sock")
}

func printConfig(out io.Writer, opts options, model string, profile repoSettings) error {
	_, err := fmt.Fprintf(out, "Provider: gitea\nModel: %s\nDiff limit: %d bytes\nTimeout: %s\n"+
		"Response language: %s\nPublish output: %t\nIgnore patterns: %d\nCommands with repository instructions: %d\n",
		safeText(model), opts.maxDiffBytes, opts.timeout, profile.language, !opts.dryRun && !profile.noPublish,
		len(profile.ignore), len(profile.instructions))
	return err
}
