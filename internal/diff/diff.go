package diff

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	hunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@(?: .*)?$`)
	gitHeader  = regexp.MustCompile(`^("(?:[^"\\]|\\.)*"|a/.+?) ("(?:[^"\\]|\\.)*"|b/.+)$`)
)

type lineRange struct{ first, last int }

type filePatch struct {
	changedLines     []lineRange
	newHunks         []lineRange
	oldHunks         []lineRange
	raw              string
	created, removed bool
	adds, deletes    int
}

type Patch map[string]filePatch

func (p Patch) FileStats(name string) (additions, deletions int, ok bool) {
	file, ok := p[name]
	return file.adds, file.deletes, ok
}

func (p Patch) FileDiff(name string) string {
	return p[name].raw
}

func (p Patch) HasLineRange(name string, first, last int, side string) bool {
	file := p[name]
	ranges := file.newHunks
	if side == "old" {
		ranges = file.oldHunks
	}
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i].last >= first })
	return i < len(ranges) && ranges[i].first <= first && ranges[i].last >= last
}

func (p Patch) HasAddedLine(name string, line int) bool {
	ranges := p[name].changedLines
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i].last >= line })
	return i < len(ranges) && ranges[i].first <= line
}

type section struct {
	oldPath, newPath string
	patch            filePatch
	oldLeft, newLeft int
	newLine          int
	oldEnd           int
	inHunk           bool
	hasChange        bool
}

// Parse checks every hunk and records changed line counts and added line numbers.
func Parse(raw string) (Patch, error) {
	if !utf8.ValidString(raw) {
		return nil, fmt.Errorf("Gitea diff contains invalid UTF-8")
	}
	p := make(Patch)
	if raw == "" {
		return p, nil
	}
	if !strings.HasSuffix(raw, "\n") {
		return nil, fmt.Errorf("Gitea diff ends in an incomplete line")
	}
	var current *section
	offset, sectionStart := 0, 0
	for line := range strings.SplitAfterSeq(raw, "\n") {
		if line == "" {
			break
		}
		lineStart := offset
		offset += len(line)
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if header, ok := strings.CutPrefix(line, "diff --git "); ok {
			if err := current.finish(p, raw[sectionStart:lineStart]); err != nil {
				return nil, err
			}
			var err error
			sectionStart = lineStart
			current, err = start(header)
			if err != nil {
				return nil, err
			}
			continue
		}
		if current == nil {
			return nil, fmt.Errorf("expected a Git diff header")
		}
		if err := current.consume(line); err != nil {
			return nil, err
		}
	}
	if err := current.finish(p, raw[sectionStart:]); err != nil {
		return nil, err
	}
	return p, nil
}

func start(header string) (*section, error) {
	parts := gitHeader.FindStringSubmatch(header)
	if parts == nil {
		return nil, fmt.Errorf("invalid Git diff file header")
	}
	a, b := parts[1], parts[2]
	// An unchanged path can itself contain the delimiter " b/".
	if value, ok := strings.CutPrefix(header, "a/"); ok && len(value) > 3 {
		middle := (len(value) - 3) / 2
		if value[middle:middle+3] == " b/" && value[:middle] == value[middle+3:] {
			a, b = "a/"+value[:middle], "b/"+value[middle+3:]
		}
	}
	oldPath, err := filePath(a, "a/")
	if err != nil {
		return nil, err
	}
	newPath, err := filePath(b, "b/")
	if err != nil {
		return nil, err
	}
	return &section{oldPath: oldPath, newPath: newPath}, nil
}

func filePath(raw, prefix string) (string, error) {
	raw = strings.TrimSuffix(raw, "\t")
	if raw == "/dev/null" && prefix != "" {
		return "", nil
	}
	if strings.HasPrefix(raw, "\"") {
		decoded, err := strconv.Unquote(raw)
		if err != nil || !utf8.ValidString(decoded) {
			return "", fmt.Errorf("invalid quoted Git diff path")
		}
		raw = decoded
	}
	name, ok := strings.CutPrefix(raw, prefix)
	if !ok || name == "" {
		return "", fmt.Errorf("invalid Git diff path")
	}
	return name, nil
}

func (s *section) consume(line string) error {
	if strings.HasPrefix(line, "@@ ") {
		return s.beginHunk(line)
	}
	if s.inHunk {
		return s.consumeHunk(line)
	}
	var err error
	switch {
	case strings.HasPrefix(line, "--- "):
		s.oldPath, err = filePath(line[4:], "a/")
	case strings.HasPrefix(line, "+++ "):
		s.newPath, err = filePath(line[4:], "b/")
	case strings.HasPrefix(line, "rename from "):
		s.oldPath, err = filePath(line[len("rename from "):], "")
	case strings.HasPrefix(line, "rename to "):
		s.newPath, err = filePath(line[len("rename to "):], "")
		s.hasChange = true
	case strings.HasPrefix(line, "copy from "):
		s.oldPath, err = filePath(line[len("copy from "):], "")
	case strings.HasPrefix(line, "copy to "):
		s.newPath, err = filePath(line[len("copy to "):], "")
		s.hasChange = true
	case strings.HasPrefix(line, "new file mode "):
		s.hasChange, s.patch.created = true, true
	case strings.HasPrefix(line, "deleted file mode "):
		s.hasChange, s.patch.removed = true, true
	case strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(line, " differ"), strings.HasPrefix(line, "new mode "):
		s.hasChange = true
	case strings.HasPrefix(line, "index "), strings.HasPrefix(line, "similarity index "),
		strings.HasPrefix(line, "dissimilarity index "), strings.HasPrefix(line, "old mode "):
	default:
		return fmt.Errorf("unrecognized Git diff metadata")
	}
	return err
}

func (s *section) beginHunk(line string) error {
	parts := hunkHeader.FindStringSubmatch(line)
	if s.oldLeft != 0 || s.newLeft != 0 || parts == nil {
		return fmt.Errorf("invalid or incomplete Git diff hunk")
	}
	numbers := [4]int{}
	for i, value := range parts[1:] {
		if value == "" {
			numbers[i] = 1
			continue
		}
		number, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return fmt.Errorf("Git diff hunk line or length is out of range")
		}
		numbers[i] = int(number)
	}
	oldStart, oldCount, newStart, newCount := numbers[0], numbers[1], numbers[2], numbers[3]
	oldNext, newNext := int64(oldStart)+int64(oldCount), int64(newStart)+int64(newCount)
	// A zero-length side identifies the preceding line, not the next line.
	if oldCount == 0 {
		oldStart++
		oldNext++
	}
	if newCount == 0 {
		newStart++
		newNext++
	}
	if (numbers[0] == 0 && oldCount > 0) || (numbers[2] == 0 && newCount > 0) ||
		(oldCount == 0 && newCount == 0) || oldStart < s.oldEnd || newStart < s.newLine ||
		oldNext > 1<<31-1 || newNext > 1<<31-1 {
		return fmt.Errorf("invalid Git diff hunk range")
	}
	s.oldLeft, s.newLeft, s.newLine, s.oldEnd = oldCount, newCount, newStart, int(oldNext)
	if oldCount > 0 {
		s.patch.oldHunks = append(s.patch.oldHunks, lineRange{oldStart, int(oldNext) - 1})
	}
	if newCount > 0 {
		s.patch.newHunks = append(s.patch.newHunks, lineRange{newStart, int(newNext) - 1})
	}
	s.inHunk, s.hasChange = true, true
	return nil
}

func (s *section) consumeHunk(line string) error {
	if line == `\ No newline at end of file` {
		return nil
	}
	if line == "" {
		return fmt.Errorf("unprefixed line in Git diff")
	}
	switch line[0] {
	case ' ':
		s.oldLeft--
		s.newLeft--
		s.newLine++
	case '-':
		s.oldLeft--
		s.patch.deletes++
	case '+':
		ranges := s.patch.changedLines
		if size := len(ranges); size > 0 && ranges[size-1].last+1 == s.newLine {
			ranges[size-1].last = s.newLine
		} else {
			s.patch.changedLines = append(ranges, lineRange{s.newLine, s.newLine})
		}
		s.newLeft--
		s.patch.adds++
		s.newLine++
	default:
		return fmt.Errorf("unexpected Git diff hunk line")
	}
	if s.oldLeft < 0 || s.newLeft < 0 {
		return fmt.Errorf("Git diff hunk exceeds its declared length")
	}
	return nil
}

func (s *section) finish(p Patch, raw string) error {
	if s == nil {
		return nil
	}
	name := s.newPath
	if name == "" {
		name = s.oldPath
	}
	if !s.hasChange || s.oldLeft != 0 || s.newLeft != 0 || name == "" || (s.patch.created && s.patch.removed) {
		return fmt.Errorf("incomplete Git diff section for %q", name)
	}
	if prior, exists := p[name]; exists {
		// Git emits a deleted section followed by a created section for file type changes.
		if (prior.created == s.patch.created) || (prior.removed == s.patch.removed) || (prior.created && prior.removed) ||
			(!prior.created && !prior.removed) || (!s.patch.created && !s.patch.removed) {
			return fmt.Errorf("duplicate Git diff section for %q", name)
		}
		s.patch.changedLines = append(prior.changedLines, s.patch.changedLines...)
		s.patch.oldHunks = append(prior.oldHunks, s.patch.oldHunks...)
		s.patch.newHunks = append(prior.newHunks, s.patch.newHunks...)
		s.patch.adds += prior.adds
		s.patch.deletes += prior.deletes
		s.patch.created, s.patch.removed = true, true
		raw = prior.raw + raw
	}
	s.patch.raw = raw
	p[name] = s.patch
	return nil
}
