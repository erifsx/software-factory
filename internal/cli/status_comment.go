package cli

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/erifsx/software-factory/internal/frame"
	"github.com/erifsx/software-factory/internal/github"
)

const (
	// statusMarker is the first line of the sticky frame status comment.
	statusMarker = "<!-- factory:frame-status v1 -->"
	// ratifyTrigger is the text frame-verify.yml looks for in comments; the
	// status comment must never contain it.
	ratifyTrigger = "factory:ratify"
)

// statusKind is the verdict the sticky status comment reports.
type statusKind int

const (
	statusNone     statusKind = iota // no frame changes
	statusRatified                   // every frame change is signed
	statusUnsigned                   // some frame change lacks a signature
)

// mdText escapes s for markdown and inline HTML: every ASCII character other
// than letters, digits, space, '/', '.', '-' and those in keep becomes a
// numeric character reference, so a crafted path cannot add markup, links,
// mentions, table cells or the ratify trigger. Run paths through display first.
func mdText(s, keep string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= utf8.RuneSelf,
			r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == ' ', r == '/', r == '.', r == '-', strings.ContainsRune(keep, r):
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, "&#%d;", r)
		}
	}
	return b.String()
}

// finishStatus makes sure a body can never contain the ratify trigger, as a
// last line of defence behind mdText.
func finishStatus(body string) string {
	return strings.ReplaceAll(body, ratifyTrigger, "factory&#58;ratify")
}

// unsignedStatusBody is the sticky comment for unsigned frame changes: each
// path with its owners on the base frame, and how to ratify. It stays within
// maxSummary runes; rows that do not fit are counted as "… N more".
func unsignedStatusBody(n int, code string, base *frame.Frame, paths []string) string {
	head := statusMarker + "\n" +
		"## 🔒 Frame change needs an owner signature\n\n" +
		"This pull request changes guardrail (frame) files without a valid owner signature, " +
		"so the `factory/frame` check stays red until an owner signs.\n\n" +
		"| Path | Owners |\n|---|---|\n"
	tail := fmt.Sprintf("\n**To ratify**, an owner of these paths runs:\n\n"+
		"```sh\n"+
		"factory frame ratify %d\n"+
		"factory frame ratify %d --sign %s --as <your-github-login>\n"+
		"```\n\n"+
		"The current code is `%s`; a new push changes it, so list the changes again before signing. "+
		"Signing uses the owner's configured signer (`signing.signer` in `~/.config/factory/factory.yaml`, "+
		"or `--signer op:op://<vault>/<item>`). A ratification counts only when it is posted from the "+
		"signer's own GitHub account.\n\n"+
		"**Why:** guardrail files can only change with an owner's signature. "+
		"If this change wasn't intended, fix the code, not the rule.\n", n, n, code, code)
	const reserve = 48 // room for the "… N more" row
	var b strings.Builder
	b.WriteString(head)
	size := utf8.RuneCountInString(head) + utf8.RuneCountInString(tail) + reserve
	for i, p := range paths {
		var owners []frame.Owner
		if base != nil {
			owners = base.Owners(p)
		}
		row := fmt.Sprintf("| <code>%s</code> | %s |\n", mdText(display(p), ""), mdText(formatOwners(owners), "@:()"))
		if size += utf8.RuneCountInString(row); size > maxSummary {
			fmt.Fprintf(&b, "| … %d more | |\n", len(paths)-i)
			break
		}
		b.WriteString(row)
	}
	b.WriteString(tail)
	return finishStatus(b.String())
}

// ratifiedStatusBody is the sticky comment once every frame change is signed.
func ratifiedStatusBody(code string, signers []string) string {
	heading := "## ✅ Frame change ratified"
	if len(signers) > 0 {
		names := make([]string, len(signers))
		for i, s := range signers {
			names[i] = "@" + mdText(s, "")
		}
		heading += " by " + strings.Join(names, ", ")
	}
	return finishStatus(fmt.Sprintf("%s\n%s\n\nEvery frame change in this pull request carries a valid owner signature (code `%s`).\n",
		statusMarker, heading, code))
}

// noFrameStatusBody is the sticky comment once a PR no longer changes the frame.
func noFrameStatusBody() string {
	return statusMarker + "\n## ✅ No frame changes\n\nThis pull request no longer changes any frame files.\n"
}

// isStatusComment reports whether body starts with the status marker line.
func isStatusComment(body string) bool {
	first, _, _ := strings.Cut(body, "\n")
	return strings.TrimSpace(first) == statusMarker
}

// upsertStatusComment creates or updates the sticky status comment of PR n.
// Only a comment that starts with the marker AND was posted by this client's
// own account counts (the newest, if several); comments by anyone else are
// never edited. A comment is created only for unsigned changes, so PRs that
// never touched the frame stay quiet.
func upsertStatusComment(c github.Client, repo string, n int, kind statusKind, body string) error {
	comments, err := c.Comments(repo, n)
	if err != nil {
		return err
	}
	var marked []github.Comment
	for _, cm := range comments {
		if isStatusComment(cm.Body) {
			marked = append(marked, cm)
		}
	}
	var mine *github.Comment
	if len(marked) > 0 {
		self, err := c.AuthenticatedLogin()
		if err != nil {
			return fmt.Errorf("cannot tell which status comment is ours: %w", err)
		}
		for i := len(marked) - 1; i >= 0; i-- {
			if marked[i].Author != "" && strings.EqualFold(marked[i].Author, self) {
				mine = &marked[i]
				break
			}
		}
	}
	if mine == nil {
		if kind != statusUnsigned {
			return nil
		}
		return c.Comment(repo, n, body)
	}
	if mine.Body == body {
		return nil
	}
	return c.UpdateComment(repo, mine.ID, body)
}
