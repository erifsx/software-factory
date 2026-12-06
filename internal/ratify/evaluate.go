package ratify

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/erifsx/software-factory/internal/frame"
)

// maxVerifyCalls bounds ssh-keygen invocations per Evaluate.
const maxVerifyCalls = 64

// TeamResolver lists the GitHub logins in a team ("org/team").
type TeamResolver interface {
	Members(team string) ([]string, error)
}

// Status is the result of evaluating ratification coverage.
type Status struct {
	Ratified bool
	Unsigned []string // changed frame paths lacking a valid owner signature
	Signers  []string // principals with a valid owner signature, sorted
}

// Evaluate reports which paths in current.Files are covered by a valid owner
// signature. Callers pass only frame paths. Nothing taken from a comment body
// is trusted: a ratification counts only if it was posted by its principal
// (Author, case-insensitively), its payload is byte-identical to current and
// its signature verifies over current's canonical bytes. The author check
// comes first, so comments by other users never use up the verify budget.
func Evaluate(f *frame.Frame, current Payload, rs []Ratification, allowedSigners []byte, teams TeamResolver) (Status, error) {
	cc, err := current.Canonical()
	if err != nil {
		return Status{}, err
	}
	teamCache := map[string][]string{}
	isMember := func(team, principal string) (bool, error) {
		if teams == nil {
			return false, nil
		}
		members, ok := teamCache[team]
		if !ok {
			var err error
			members, err = teams.Members(team)
			if err != nil {
				return false, err
			}
			teamCache[team] = members
		}
		for _, m := range members {
			if strings.EqualFold(m, principal) {
				return true, nil
			}
		}
		return false, nil
	}
	owns := func(path, principal string) (bool, error) {
		for _, o := range f.Owners(path) {
			if o.Login != "" && strings.EqualFold(o.Login, principal) {
				return true, nil
			}
			if o.Team != "" {
				ok, err := isMember(o.Team, principal)
				if err != nil || ok {
					return ok, err
				}
			}
		}
		return false, nil
	}
	ownsAny := func(principal string) (bool, error) {
		for _, file := range current.Files {
			ok, err := owns(file.Path, principal)
			if err != nil || ok {
				return ok, err
			}
		}
		return false, nil
	}

	var valid []Ratification
	verified := map[string]bool{}
	tried := map[string]bool{}
	verifyCalls := 0
	for _, r := range rs {
		if !strings.EqualFold(r.Author, r.Principal) {
			continue
		}
		if !principalRE.MatchString(r.Principal) || verified[r.Principal] {
			continue
		}
		cr, err := r.Payload.Canonical()
		if err != nil || !bytes.Equal(cr, cc) {
			continue
		}
		ok, err := ownsAny(r.Principal)
		if err != nil {
			return Status{}, err
		}
		if !ok {
			continue
		}
		key := r.Principal + "\x00" + string(r.Sig)
		if tried[key] {
			continue
		}
		tried[key] = true
		if verifyCalls >= maxVerifyCalls {
			return Status{}, fmt.Errorf("too many candidate ratifications")
		}
		verifyCalls++
		if Verify(cc, r.Sig, allowedSigners, r.Principal) != nil {
			continue
		}
		verified[r.Principal] = true
		valid = append(valid, r)
	}

	st := Status{}
	for _, file := range current.Files {
		covered := false
		for _, r := range valid {
			ok, err := owns(file.Path, r.Principal)
			if err != nil {
				return Status{}, err
			}
			if ok {
				covered = true
				break
			}
		}
		if !covered {
			st.Unsigned = append(st.Unsigned, file.Path)
		}
	}
	for _, r := range valid {
		st.Signers = append(st.Signers, r.Principal)
	}
	sort.Strings(st.Signers)
	sort.Strings(st.Unsigned)
	st.Ratified = len(st.Unsigned) == 0
	return st, nil
}
