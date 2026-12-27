package sourcearchive

import (
	"bytes"
	"os"
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

type gitRule struct {
	base, pattern             string
	dirOnly, basename, negate bool
}

type gitIgnore []gitRule

// WalkDir is depth-first. Drop nested rules when leaving their directory.
func (rules gitIgnore) forPath(name string) gitIgnore {
	for len(rules) > 0 && !strings.HasPrefix(name, rules[len(rules)-1].base) {
		rules = rules[:len(rules)-1]
	}
	return rules
}

func (rules gitIgnore) load(root *os.Root, dir string) (gitIgnore, error) {
	name := path.Join(dir, ".gitignore")
	data, err := readIgnore(root, name)
	if err != nil || data == nil {
		return rules, err
	}
	base := strings.TrimSuffix(name, ".gitignore")
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	for raw := range strings.Lines(string(data)) {
		line := trimGitTrailingSpaces(strings.TrimRight(raw, "\r\n"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negate := false
		if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		} else {
			line, negate = strings.CutPrefix(line, "!")
		}
		pattern, dirOnly := strings.CutSuffix(line, "/")
		basename := !strings.Contains(pattern, "/")
		pattern = strings.TrimPrefix(pattern, "/")
		if pattern == "" {
			continue
		}
		// Git treats braces literally, unlike doublestar's alternation syntax.
		pattern = strings.ReplaceAll(strings.ReplaceAll(pattern, "{", `\{`), "}", `\}`)
		if !doublestar.ValidatePattern(pattern) {
			return nil, &PathError{name, ErrInvalidPath}
		}
		rules = append(rules, gitRule{base: base, pattern: pattern, dirOnly: dirOnly, basename: basename, negate: negate})
	}
	return rules, nil
}

// trimGitTrailingSpaces removes unescaped trailing spaces and unescapes a
// trailing "\ " sequence per gitignore semantics.
func trimGitTrailingSpaces(line string) string {
	end := len(line)
	for end > 0 && line[end-1] == ' ' {
		backslashes := 0
		for i := end - 2; i >= 0 && line[i] == '\\'; i-- {
			backslashes++
		}
		if backslashes%2 == 1 {
			// Remove the single escaping backslash before this trailing space.
			return line[:end-2] + " "
		}
		end--
	}
	return line[:end]
}

func (rules gitIgnore) ignored(name string, dir bool) bool {
	for i := len(rules) - 1; i >= 0; i-- {
		rule := rules[i]
		if rule.dirOnly && !dir {
			continue
		}
		target := strings.TrimPrefix(name, rule.base)
		if rule.basename {
			target = path.Base(name)
		}
		if strings.TrimSuffix(rule.pattern, "/**") == target && strings.HasSuffix(rule.pattern, "/**") {
			continue
		}
		if ok, _ := doublestar.Match(rule.pattern, target); ok {
			return !rule.negate
		}
	}
	return false
}
