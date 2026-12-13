package usercli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// A managed block is a run of lines this program owns inside a file a
// person also edits, such as ~/.ssh/config, fenced by marker comments so
// it can be found, replaced and removed again without touching anything
// else. Both ssh_config and HTCondor configuration take # comments.

func blockBegin(name string) string { return "# BEGIN htcondor-api " + name }
func blockEnd(name string) string   { return "# END htcondor-api " + name }

// findManagedBlock returns the line indexes of the block's markers, or
// -1, -1 when there is none.
func findManagedBlock(lines []string, name string) (int, int, error) {
	begin, end := -1, -1
	for i, l := range lines {
		switch strings.TrimSpace(l) {
		case blockBegin(name):
			if begin >= 0 {
				return 0, 0, fmt.Errorf("two %q lines", blockBegin(name))
			}
			begin = i
		case blockEnd(name):
			if begin < 0 || end >= 0 {
				return 0, 0, fmt.Errorf("%q without %q before it", blockEnd(name), blockBegin(name))
			}
			end = i
		}
	}
	if begin >= 0 && end < 0 {
		return 0, 0, fmt.Errorf("%q without %q after it", blockBegin(name), blockEnd(name))
	}
	return begin, end, nil
}

// readLines reads a text file as lines, without the final newline. A
// missing file is no lines.
func readLines(path string) ([]string, bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: a configuration file of the user's own
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil, true, nil
	}
	return strings.Split(text, "\n"), true, nil
}

// setManagedBlock makes the file at path hold body as the block called
// name, or no such block when body is nil. A block already there is
// replaced where it stands, so one a person has moved stays moved; a new
// one goes at the top of the file when atTop, at the end otherwise.
//
// A symbolic link is followed and its target rewritten, so a file kept in
// a dotfiles repository stays there. A new file gets newMode; an existing
// one keeps its own. It reports whether the file changed.
func setManagedBlock(path, name string, body []string, atTop bool, newMode os.FileMode) (bool, error) {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	lines, exists, err := readLines(path)
	if err != nil {
		return false, err
	}
	begin, end, err := findManagedBlock(lines, name)
	if err != nil {
		return false, fmt.Errorf("%s: %w; fix it by hand", path, err)
	}

	var block []string
	if body != nil {
		block = append(append([]string{blockBegin(name)}, body...), blockEnd(name))
	}
	var out []string
	switch {
	case begin >= 0:
		rest := lines[end+1:]
		if body == nil && begin == 0 && len(rest) > 0 && strings.TrimSpace(rest[0]) == "" {
			// The blank line a block added at the top put after itself.
			rest = rest[1:]
		}
		out = append(append(append(out, lines[:begin]...), block...), rest...)
	case body == nil:
		return false, nil
	case atTop:
		out = append(out, block...)
		if len(lines) > 0 {
			out = append(append(out, ""), lines...)
		}
	default:
		out = append(out, lines...)
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, block...)
	}
	if exists && slices.Equal(out, lines) {
		return false, nil
	}

	mode := newMode
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	text := strings.Join(out, "\n")
	if text != "" {
		text += "\n"
	}
	if err := writeFileAtomicMode(path, []byte(text), mode); err != nil {
		return false, fmt.Errorf("writing %s: %w", path, err)
	}
	return true, nil
}
