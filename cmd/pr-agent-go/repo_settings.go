package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"pr-agent-go/internal/gitea"
)

type repoSettings struct {
	language     string
	instructions map[string]string
	ignore       []*regexp.Regexp
	noPublish    bool
}

var locale = regexp.MustCompile(`^[A-Za-z]{2,8}(-[A-Za-z0-9]{1,8}){0,4}$`)

// This reader recognizes the string, string array, and boolean settings used by
// the agent. Other TOML values are skipped so Python-only settings can coexist.
func readRepoSettings(text string) (repoSettings, error) {
	out := repoSettings{instructions: make(map[string]string)}
	const sections = " pr_reviewer pr_description pr_questions pr_add_docs pr_update_changelog pr_generate_labels "
	var group string
	for i := 0; i < len(text); {
		switch text[i] {
		case ' ', '\t', '\r', '\n':
			i++
			continue
		case '#':
			i = skipLine(text, i)
			continue
		case '[':
			end := skipLine(text, i)
			line, _, _ := strings.Cut(text[i:end], "#")
			group = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "[]"))
			i = end
			continue
		}
		end := skipLine(text, i)
		key, _, ok := strings.Cut(text[i:end], "=")
		if !ok {
			i = end
			continue
		}
		valueStart := i + len(key) + 1
		key = strings.TrimSpace(key)
		selectedInstruction := key == "extra_instructions" && group != "" && strings.Contains(sections, " "+group+" ")
		atoms, bare, next, err := configValue(text, valueStart)
		if err != nil {
			return out, fmt.Errorf("read .pr_agent.toml setting %s.%s: %w", group, key, err)
		}
		i = next
		switch {
		case group == "ignore" && (key == "glob" || key == "regex"):
			if atoms == nil || bare != "" || len(atoms) > 128 {
				return out, fmt.Errorf(".pr_agent.toml %s requires up to 128 strings", key)
			}
			for _, rule := range atoms {
				if len(rule) == 0 || len(rule) > 256 {
					return out, fmt.Errorf(".pr_agent.toml ignore patterns must be 1 to 256 bytes")
				}
				if key == "glob" {
					rule = globRegex(rule)
				}
				pattern, err := regexp.Compile(rule)
				if err != nil {
					return out, fmt.Errorf("invalid .pr_agent.toml %s pattern: %w", key, err)
				}
				out.ignore = append(out.ignore, pattern)
			}
		case group == "config" && key == "response_language":
			if len(atoms) != 1 || bare != "" || !locale.MatchString(atoms[0]) {
				return out, fmt.Errorf(".pr_agent.toml response_language requires a language tag")
			}
			out.language = atoms[0]
		case group == "config" && key == "publish_output":
			if len(atoms) != 0 || (bare != "true" && bare != "false") {
				return out, fmt.Errorf(".pr_agent.toml publish_output requires a boolean")
			}
			out.noPublish = bare == "false"
		case selectedInstruction:
			if len(atoms) != 1 || bare != "" || len(atoms[0]) > 8192 {
				return out, fmt.Errorf(".pr_agent.toml %s.extra_instructions requires a string up to 8192 bytes", group)
			}
			out.instructions[group] = atoms[0]
		}
	}
	return out, nil
}

func (s repoSettings) include(files []gitea.ChangedFile) []gitea.ChangedFile {
	if len(s.ignore) == 0 {
		return files
	}
	var included []gitea.ChangedFile
	for _, f := range files {
		if !s.ignored(f.Name) {
			included = append(included, f)
		}
	}
	return included
}

func (s repoSettings) ignored(name string) bool {
	for _, re := range s.ignore {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

func (s repoSettings) instructionsFor(command string) string {
	key := map[string]string{
		"review": "pr_reviewer", "describe": "pr_description", "ask": "pr_questions", "ask_line": "pr_questions",
		"add_docs": "pr_add_docs", "update_changelog": "pr_update_changelog", "generate_labels": "pr_generate_labels",
	}[command]
	return s.instructions[key]
}

func globRegex(pattern string) string {
	r := new(strings.Builder)
	r.WriteString("^")
	pattern = strings.TrimPrefix(pattern, "/")
	if !strings.ContainsRune(pattern, '/') {
		r.WriteString("(?:.*/)?")
	}
	for len(pattern) > 0 {
		switch {
		case strings.HasPrefix(pattern, "**/"):
			r.WriteString("(?:.*/)?")
			pattern = pattern[3:]
		case strings.HasPrefix(pattern, "**"):
			r.WriteString(".*")
			pattern = pattern[2:]
		case pattern[0] == '*':
			r.WriteString("[^/]*")
			pattern = pattern[1:]
		case pattern[0] == '?':
			r.WriteString("[^/]")
			pattern = pattern[1:]
		default:
			next := strings.IndexAny(pattern, "*?")
			if next < 0 {
				next = len(pattern)
			}
			r.WriteString(regexp.QuoteMeta(pattern[:next]))
			pattern = pattern[next:]
		}
	}
	return r.String() + "$"
}

func skipLine(text string, index int) int {
	if n := strings.IndexByte(text[index:], '\n'); n >= 0 {
		return index + n + 1
	}
	return len(text)
}

func configValue(text string, start int) ([]string, string, int, error) {
	var atoms []string
	var bare string
	depth := 0
	for i := start; i < len(text); {
		switch text[i] {
		case '"', '\'':
			value, next, err := configString(text, i)
			if err != nil {
				return nil, "", i, err
			}
			atoms = append(atoms, value)
			i = next
		case '[', '{':
			if atoms == nil {
				atoms = make([]string, 0)
			}
			depth++
			i++
		case ']', '}':
			depth--
			if depth < 0 {
				return nil, "", i, fmt.Errorf("unexpected closing delimiter")
			}
			i++
		case '#':
			i = skipLine(text, i)
			if depth == 0 {
				return atoms, bare, i, nil
			}
		case '\n':
			i++
			if depth == 0 {
				return atoms, bare, i, nil
			}
		case '\t', '\r', ' ', ',':
			i++
		default:
			end := i + 1
			for end < len(text) && !strings.ContainsRune(" \t\r\n#,\"'[]{}", rune(text[end])) {
				end++
			}
			bare = text[i:end]
			i = end
		}
	}
	if depth != 0 {
		return nil, "", len(text), fmt.Errorf("unterminated array or table")
	}
	return atoms, bare, len(text), nil
}

func configString(text string, start int) (string, int, error) {
	quote := text[start]
	delimiter := string(quote)
	if strings.HasPrefix(text[start:], strings.Repeat(delimiter, 3)) {
		delimiter = strings.Repeat(delimiter, 3)
	}
	i := start + len(delimiter)
	if len(delimiter) == 3 {
		if strings.HasPrefix(text[i:], "\r\n") {
			i += 2
		} else if strings.HasPrefix(text[i:], "\n") {
			i++
		}
	}
	out := new(strings.Builder)
	for i < len(text) {
		if strings.HasPrefix(text[i:], delimiter) {
			return out.String(), i + len(delimiter), nil
		}
		if text[i] == '\n' && len(delimiter) == 1 {
			break
		}
		if text[i] != '\\' || quote == '\'' {
			out.WriteByte(text[i])
			i++
			continue
		}
		rest := text[i+1:]
		if len(delimiter) == 3 {
			rest = strings.TrimLeft(rest, " \t")
			if strings.HasPrefix(rest, "\r\n") || strings.HasPrefix(rest, "\n") {
				i = len(text) - len(strings.TrimLeft(rest, " \r\n\t"))
				continue
			}
		}
		if len(rest) == 0 {
			break
		}
		width := 2
		switch rest[0] {
		case 'u':
			width = 6
		case 'U':
			width = 10
		case 'b', 't', 'n', 'f', 'r', '\\', '"':
		default:
			return "", i, fmt.Errorf("invalid string escape")
		}
		if i+width > len(text) {
			break
		}
		value, err := strconv.Unquote("\"" + text[i:i+width] + "\"")
		if err != nil {
			return "", i, err
		}
		out.WriteString(value)
		i += width
	}
	return "", i, fmt.Errorf("unterminated string")
}
