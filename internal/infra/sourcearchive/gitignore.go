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
		line := strings.TrimRight(raw, "\r\n")
		for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, `\ `) {
			line = strings.TrimSuffix(line, " ")
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pattern, negate := strings.CutPrefix(line, "!")
		pattern, dirOnly := strings.CutSuffix(pattern, "/")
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
