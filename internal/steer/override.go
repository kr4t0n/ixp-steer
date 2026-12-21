package steer

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// maxOverrideBytes bounds the override file; a real one is a few lines.
const maxOverrideBytes = 64 << 10

// ParseOverride reads lines of "drain <node>" or "ready <node>". Blank lines
// and lines starting with '#' are skipped. Any bad line rejects the whole
// file, so a typo never applies half an override.
func ParseOverride(r io.Reader, known map[string]bool) (map[string]Action, error) {
	out := map[string]Action{}
	sc := bufio.NewScanner(io.LimitReader(r, maxOverrideBytes))
	for ln := 1; sc.Scan(); ln++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, fmt.Errorf("override line %d: want \"drain <node>\" or \"ready <node>\"", ln)
		}
		var a Action
		switch f[0] {
		case "drain":
			a = ForceDrain
		case "ready":
			a = ForceReady
		default:
			return nil, fmt.Errorf("override line %d: unknown action %q", ln, f[0])
		}
		if !known[f[1]] {
			return nil, fmt.Errorf("override line %d: unknown node %q", ln, f[1])
		}
		if _, dup := out[f[1]]; dup {
			return nil, fmt.Errorf("override line %d: node %q listed twice", ln, f[1])
		}
		out[f[1]] = a
	}
	return out, sc.Err()
}

// ReadOverride reads the override file at path. A missing file means no
// override.
func ReadOverride(path string, known map[string]bool) (map[string]Action, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Action{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseOverride(f, known)
}
