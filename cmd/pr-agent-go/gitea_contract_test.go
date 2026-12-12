package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type contractFixture struct {
	Operations map[string]contractOperation
	Scenarios  []contractScenario
}

type contractScenario struct {
	Name           string
	Args           []string
	Steps          []string
	Env            map[string]string
	ErrorContains  string `json:"error_contains"`
	StdoutContains string `json:"stdout_contains"`
}

type contractOperation struct {
	Method       string
	Host         string
	Path         string
	Query        url.Values
	Headers      http.Header
	RequestText  *string           `json:"request_text"`
	RequestJSON  json.RawMessage   `json:"request_json"`
	BodyContains map[string]string `json:"body_contains"`
	Response     contractResponse
}

type contractResponse struct {
	Status  int
	Headers http.Header
	JSON    json.RawMessage
	Text    *string
	File    string
}

func TestGiteaContractReplay(t *testing.T) {
	fixturePath := os.Getenv("PR_AGENT_GITEA_CONTRACT")
	if fixturePath == "" {
		fixturePath = "../../harness/gitea-fork/fixtures/gitea-v1.json"
	}
	replayFixture(t, fixturePath)
}

func TestTelegrafReferenceReplay(t *testing.T) {
	replayFixture(t, "../../harness/telegraf-fork/fixtures/review.json")
}

func replayFixture(t *testing.T, fixturePath string) {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(fixturePath))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	raw, err := root.ReadFile(filepath.Base(fixturePath))
	if err != nil {
		t.Fatal(err)
	}
	var fixture contractFixture
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fixture); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		t.Fatal("fixture must contain exactly one JSON object")
	}
	if len(fixture.Scenarios) == 0 {
		t.Fatal("fixture has no scenarios")
	}
	for _, scene := range fixture.Scenarios {
		t.Run(scene.Name, func(t *testing.T) {
			opNames, operations, err := materializeSteps(root, fixture, scene)
			if err != nil {
				t.Fatal(err)
			}
			replay := &contractReplay{names: opNames, operations: operations}
			env := func(key string) string {
				if value, ok := scene.Env[key]; ok {
					return value
				}
				return mockEnv(key)
			}
			var out, stderr bytes.Buffer
			err = run(t.Context(), scene.Args, env, &out, &stderr, replay)
			switch {
			case replay.mismatch != nil:
				t.Fatal(replay.mismatch)
			case replay.next != len(operations):
				t.Fatalf("CLI stopped before exchange %d (%s): %v", replay.next+1, opNames[replay.next], err)
			case scene.ErrorContains != "":
				if err == nil || !strings.Contains(err.Error(), scene.ErrorContains) {
					t.Fatalf("expected error containing %q, got %v", scene.ErrorContains, err)
				}
			case err != nil:
				t.Fatalf("CLI failed after exchange %d (%s): %v", replay.next, opNames[replay.next-1], err)
			}
			if !strings.Contains(out.String(), scene.StdoutContains) {
				t.Fatalf("CLI output did not contain %q", scene.StdoutContains)
			}
			t.Logf("verified %d HTTP exchanges", len(operations))
		})
	}
}

func materializeSteps(root *os.Root, fixture contractFixture, scene contractScenario) ([]string, []contractOperation, error) {
	if scene.Name == "" || len(scene.Args) == 0 || len(scene.Steps) == 0 {
		return nil, nil, fmt.Errorf("scenario needs name, args and steps")
	}
	for key := range scene.Env {
		switch key {
		case "GITEA_URL", "GITEA_WEB_URL", "CHANGE_URL", "OPENAI_BASE_URL", "OPENAI_MODEL":
		default:
			return nil, nil, fmt.Errorf("unsupported fixture environment key %q", key)
		}
	}
	operations := make([]contractOperation, 0, len(scene.Steps))
	for _, name := range scene.Steps {
		op, ok := fixture.Operations[name]
		if !ok {
			return nil, nil, fmt.Errorf("unknown exchange %q", name)
		}
		if op.Method == "" || op.Path == "" || op.Response.Status < 200 || op.Response.Status > 599 {
			return nil, nil, fmt.Errorf("exchange %q needs a method, path and valid status", name)
		}
		if op.RequestText != nil && (op.RequestJSON != nil || len(op.BodyContains) > 0) {
			return nil, nil, fmt.Errorf("exchange %q mixes text and JSON request assertions", name)
		}
		response := &op.Response
		sources := 0
		if response.File != "" {
			if !fs.ValidPath(response.File) {
				return nil, nil, fmt.Errorf("exchange %q has an invalid response file path", name)
			}
			sources++
		}
		if response.Text != nil {
			sources++
		}
		if response.JSON != nil {
			sources++
		}
		if sources > 1 {
			return nil, nil, fmt.Errorf("exchange %q has multiple response bodies", name)
		}
		if response.File != "" {
			data, err := root.ReadFile(response.File)
			if err != nil {
				return nil, nil, fmt.Errorf("read response for exchange %q: %w", name, err)
			}
			value := string(data)
			response.Text = &value
		}
		operations = append(operations, op)
	}
	return scene.Steps, operations, nil
}

type contractReplay struct {
	names      []string
	operations []contractOperation
	next       int
	mismatch   error
}

func (r *contractReplay) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if r.mismatch != nil {
		return nil, r.mismatch
	}
	if r.next == len(r.operations) {
		r.mismatch = fmt.Errorf("unexpected exchange %d: %s %s", r.next+1, req.Method, req.URL.EscapedPath())
		return nil, r.mismatch
	}
	index := r.next
	r.next++
	op := r.operations[index]
	if err := op.check(req); err != nil {
		r.mismatch = fmt.Errorf("exchange %d (%s): %w", index+1, r.names[index], err)
		return nil, r.mismatch
	}
	var body io.Reader = bytes.NewReader(op.Response.JSON)
	if op.Response.Text != nil {
		body = strings.NewReader(*op.Response.Text)
	}
	headers := op.Response.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	if op.Response.JSON != nil && headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode: op.Response.Status, Header: headers, Body: io.NopCloser(body), Request: req,
	}, nil
}

func (op contractOperation) check(req *http.Request) error {
	if req.Method != op.Method || req.URL.EscapedPath() != op.Path || (op.Host != "" && req.URL.Hostname() != op.Host) {
		return fmt.Errorf("expected %s %s%s, got %s %s%s",
			op.Method, op.Host, op.Path, req.Method, req.URL.Hostname(), req.URL.EscapedPath())
	}
	query := req.URL.Query()
	if len(query) != len(op.Query) {
		return fmt.Errorf("expected %d query parameters, got %d", len(op.Query), len(query))
	}
	for key, values := range op.Query {
		if !slices.Equal(query[key], values) {
			return fmt.Errorf("different values for query parameter %q", key)
		}
	}
	for key, values := range op.Headers {
		if !slices.Equal(req.Header.Values(key), values) {
			return fmt.Errorf("request header %q differs from the fixture", key)
		}
	}
	var data []byte
	if req.Body != nil {
		var err error
		data, err = io.ReadAll(req.Body)
		if err != nil {
			return err
		}
	}
	if op.RequestText != nil {
		if string(data) != *op.RequestText {
			return fmt.Errorf("request body differs from expected text")
		}
		return nil
	}
	if op.RequestJSON == nil && len(op.BodyContains) == 0 {
		if len(data) > 0 {
			return fmt.Errorf("unexpected request body")
		}
		return nil
	}
	got, err := contractJSON(data)
	if err != nil {
		return fmt.Errorf("expected a JSON request body: %w", err)
	}
	if op.RequestJSON != nil {
		want, err := contractJSON(op.RequestJSON)
		if err != nil {
			return err
		}
		if err := matchContractJSON(want, got, "$"); err != nil {
			return err
		}
	}
	object, _ := got.(map[string]any)
	for key, contains := range op.BodyContains {
		actual, _ := object[key].(string)
		if !strings.Contains(actual, contains) {
			return fmt.Errorf("request field %q does not contain expected text", key)
		}
	}
	return nil
}

func contractJSON(raw []byte) (any, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("unexpected data after the JSON body")
	}
	return value, nil
}

func matchContractJSON(want, got any, field string) error {
	switch expected := want.(type) {
	case map[string]any:
		object, ok := got.(map[string]any)
		if !ok {
			return fmt.Errorf("expected a JSON object at %s", field)
		}
		for key, value := range expected {
			next := field + "." + key
			actual, ok := object[key]
			if !ok {
				return fmt.Errorf("missing request field %s", next)
			}
			if err := matchContractJSON(value, actual, next); err != nil {
				return err
			}
		}
	case []any:
		items, ok := got.([]any)
		if !ok || len(items) != len(expected) {
			return fmt.Errorf("expected an array of %d entries at %s", len(expected), field)
		}
		for i, item := range expected {
			if err := matchContractJSON(item, items[i], fmt.Sprintf("%s[%d]", field, i)); err != nil {
				return err
			}
		}
	default:
		if !reflect.DeepEqual(want, got) {
			return fmt.Errorf("different request value at %s", field)
		}
	}
	return nil
}
