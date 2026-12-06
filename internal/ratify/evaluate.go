package ratify

import (
	"bytes"
	"sort"
	"strings"

	"software-factory/internal/frame"
)

// TeamResolver lists the GitHub logins in a team ("org/team").
type TeamResolver interface {
	Members(team string) ([]string, error)
}

// Status is the result of evaluating ratification coverage.
type Status struct {
	Ratified bool
	Unsigned []string // changed frame paths lacking a valid owner signature
}

// Evaluate reports which paths in current.Files are covered by a valid owner
// signature. Callers pass only frame paths. Nothing taken from a comment is
// trusted: a ratification counts only if its payload is byte-identical to
// current and its signature verifies over current's canonical bytes.
func Evaluate(f *frame.Frame, current Payload, rs []Ratification, allowedSigners []byte, teams TeamResolver) (Status, error) {
	cc, err := current.Canonical()
	if err != nil {
		return Status{}, err
	}
	var valid []Ratification
	seen := map[string]bool{}
	for _, r := range rs {
		cr, err := r.Payload.Canonical()
		if err != nil || !bytes.Equal(cr, cc) {
			continue
		}
		key := strings.ToLower(r.Principal) + "\x00" + string(r.Sig)
		if seen[key] {
			continue
		}
		seen[key] = true
		if Verify(cc, r.Sig, allowedSigners, r.Principal) != nil {
			continue
		}
		valid = append(valid, r)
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

	st := Status{}
	for _, file := range current.Files {
		covered := false
		owners := f.Owners(file.Path)
	search:
		for _, r := range valid {
			for _, o := range owners {
				if o.Login != "" && strings.EqualFold(o.Login, r.Principal) {
					covered = true
					break search
				}
				if o.Team != "" {
					ok, err := isMember(o.Team, r.Principal)
					if err != nil {
						return Status{}, err
					}
					if ok {
						covered = true
						break search
					}
				}
			}
		}
		if !covered {
			st.Unsigned = append(st.Unsigned, file.Path)
		}
	}
	sort.Strings(st.Unsigned)
	st.Ratified = len(st.Unsigned) == 0
	return st, nil
}
