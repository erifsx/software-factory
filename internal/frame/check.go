package frame

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/erifsx/software-factory/internal/gitdiff"
)

const (
	codeownersPath = ".github/CODEOWNERS"
	bannedPath     = ".factory/banned-text.json"
	pinsPath       = ".factory/json-pins.json"
)

// Report is the combined result of a frame check.
type Report struct {
	FrameChanges []string
	Violations   []Violation
}

// Failed reports whether any rule was violated. Frame changes alone do not fail.
func (r Report) Failed() bool { return len(r.Violations) > 0 }

// ConfigError marks a missing or malformed frame or rule configuration. Callers
// must treat it as a hard failure, never as "nothing to check".
type ConfigError struct{ Err error }

func (e *ConfigError) Error() string { return e.Err.Error() }
func (e *ConfigError) Unwrap() error { return e.Err }

func configErr(format string, a ...any) error {
	return &ConfigError{Err: fmt.Errorf(format, a...)}
}

// splitRange parses "A...B" or "A..B" (an empty side means HEAD). It returns
// the left and right refs and whether the three-dot (merge-base) form was used.
func splitRange(spec string) (left, right string, threeDot bool, err error) {
	if i := strings.Index(spec, "..."); i >= 0 {
		left, right, threeDot = spec[:i], spec[i+3:], true
	} else if i := strings.Index(spec, ".."); i >= 0 {
		left, right = spec[:i], spec[i+2:]
	} else {
		return "", "", false, fmt.Errorf("range %q must look like A...B or A..B", spec)
	}
	if left == "" {
		left = "HEAD"
	}
	if right == "" {
		right = "HEAD"
	}
	if strings.Contains(left, "..") || strings.Contains(right, "..") || strings.HasPrefix(right, ".") {
		return "", "", false, fmt.Errorf("range %q is not a simple A...B or A..B", spec)
	}
	return left, right, threeDot, nil
}

// frameFrom parses a frame from CODEOWNERS content.
func frameFrom(data []byte, where string) (*Frame, error) {
	f, err := ParseFrame(data)
	if err != nil {
		return nil, configErr("%s: %w", where, err)
	}
	return f, nil
}

// Check combines the frame, the git diff, banned text and JSON pins.
//
// Frame membership (for FrameChanges and for skipping banned-text scanning) is
// the union of the CODEOWNERS frame at the base (HEAD for Staged/Worktree, the
// left side of the range, or the merge-base for A...B) and in the head state
// (index for Staged, working tree for Worktree, right side for Range), so
// editing CODEOWNERS to drop entries cannot shrink the frame used to judge
// that same change. banned-text.json and json-pins.json are read from the base
// (only when there is no base, from the head state), so a change cannot loosen
// the rules that judge it. Pinned JSON content is evaluated against the head
// state.
func Check(repoDir string, mode gitdiff.Mode, rangeSpec string) (Report, error) {
	top, err := gitdiff.TopLevel(repoDir)
	if err != nil {
		return Report{}, err
	}

	var headCfg, pinFS fs.FS // where config/CODEOWNERS and pinned files are read
	var baseRef string       // "" means no base frame
	switch mode {
	case gitdiff.Staged, gitdiff.Worktree:
		if mode == gitdiff.Staged {
			if headCfg, err = gitdiff.TreeFS(top, ""); err != nil {
				return Report{}, err
			}
		} else if headCfg, err = gitdiff.WorktreeFS(top); err != nil {
			return Report{}, err
		}
		pinFS = headCfg
		if gitdiff.HasHead(top) {
			baseRef = "HEAD"
		}
	case gitdiff.Range:
		left, right, threeDot, err := splitRange(rangeSpec)
		if err != nil {
			return Report{}, err
		}
		if threeDot {
			if left, err = gitdiff.MergeBase(top, left, right); err != nil {
				return Report{}, err
			}
		}
		if baseRef, err = gitdiff.ResolveCommit(top, left); err != nil {
			return Report{}, err
		}
		rc, err := gitdiff.ResolveCommit(top, right)
		if err != nil {
			return Report{}, err
		}
		if headCfg, err = gitdiff.TreeFS(top, rc); err != nil {
			return Report{}, err
		}
		pinFS = headCfg
	default:
		return Report{}, fmt.Errorf("frame: unknown mode %d", mode)
	}

	// Head frame: must exist, parse and carry every required entry.
	co, err := fs.ReadFile(headCfg, codeownersPath)
	if err != nil {
		return Report{}, configErr("cannot read %s: %w", codeownersPath, err)
	}
	headFrame, err := frameFrom(co, codeownersPath)
	if err != nil {
		return Report{}, err
	}
	if m := headFrame.MissingRequired(); len(m) > 0 {
		return Report{}, configErr("%s frame is missing required entries: %s", codeownersPath, strings.Join(m, ", "))
	}

	// Base frame: absent when there is no base or the file is new.
	var baseFrame *Frame
	if baseRef != "" {
		data, ok, err := gitdiff.FileAt(top, baseRef, codeownersPath)
		if err != nil {
			return Report{}, err
		}
		if ok {
			if baseFrame, err = frameFrom(data, codeownersPath+" at base"); err != nil {
				return Report{}, err
			}
		}
	}
	member := Union(baseFrame, headFrame)

	// Rule files come from the base so a change cannot loosen the rules used
	// to judge itself; with no base they come from the head side.
	readRule := func(path string) ([]byte, bool, error) {
		if baseRef != "" {
			return gitdiff.FileAt(top, baseRef, path)
		}
		data, err := fs.ReadFile(headCfg, path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return data, err == nil, err
	}
	banned := DefaultBanned()
	if data, ok, err := readRule(bannedPath); err != nil {
		return Report{}, configErr("cannot read %s: %w", bannedPath, err)
	} else if ok {
		if banned, err = LoadBanned(data); err != nil {
			return Report{}, configErr("%s: %w", bannedPath, err)
		}
	}
	var pins []Pin
	if data, ok, err := readRule(pinsPath); err != nil {
		return Report{}, configErr("cannot read %s: %w", pinsPath, err)
	} else if ok {
		if pins, err = LoadPins(data); err != nil {
			return Report{}, configErr("%s: %w", pinsPath, err)
		}
	}

	changes, err := gitdiff.Changes(top, mode, rangeSpec)
	if err != nil {
		return Report{}, err
	}

	var rep Report
	seen := map[string]bool{}
	for _, c := range changes {
		for _, p := range gitdiff.Touched(c) {
			if member.Contains(p) && !seen[p] {
				seen[p] = true
				rep.FrameChanges = append(rep.FrameChanges, p)
			}
		}
	}
	rep.Violations = append(rep.Violations, CheckBanned(changes, member, banned)...)
	rep.Violations = append(rep.Violations, CheckPins(pinFS, pins)...)
	return rep, nil
}
