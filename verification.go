package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/qoryai/integrations/contracts"
)

// verificationMark is the first line of the comment with the outcome of a verification,
// by which the adapter finds the comment again: an HTML comment, which GitHub does not
// show.
const verificationMark = "<!-- qory:verification -->"

// The fix lines of a verification that is not put on GitHub.
const (
	fixVerification     = "Update Qory Apiary, so that it sends a verification that the contract allows."
	fixVerificationLong = "Shorten the acceptance criteria of the work item, then run the stage again."
)

// proofWords is the text of the link to a proof, by the proof's kind.
var proofWords = map[string]string{
	contracts.ProofRecord:  "proof",
	contracts.ProofFilm:    "film",
	contracts.ProofPicture: "picture",
}

// CheckVerification returns a [*SubmitRefused] with the reason refused for a verification
// that [Client.KeepVerification] cannot write: its version is not a full commit id, an
// address is not one that [isVerificationURL] takes, or it has a state or a kind that
// the contract does not define. The error has the rule, never the value.
func CheckVerification(v contracts.ChangeVerification) error {
	refuse := func(rule string) error {
		return &SubmitRefused{Reason: ReasonRefused, Fix: fixVerification, Err: errors.New(rule), Message: rule}
	}
	if !commitShape.MatchString(v.Version) {
		return refuse("verification.version is not a full commit id")
	}
	if !isVerificationURL(v.URL) {
		return refuse("verification.url is not an https address")
	}
	for _, c := range v.Criteria {
		if c.State != contracts.CriterionMet && c.State != contracts.CriterionNotMet {
			return refuse("the state of a criterion of the verification is not met or not_met")
		}
		for _, p := range c.Proof {
			if proofWords[p.Kind] == "" {
				return refuse("the kind of a proof of the verification is not picture, film or record")
			}
			if !isVerificationURL(p.URL) {
				return refuse("the url of a proof of the verification is not an https address")
			}
		}
	}
	return nil
}

// isVerificationURL is whether s is https, or http to a loopback address, in the
// characters of changeURLShape and with no user. None of those characters ends the <url>
// of a Markdown link.
func isVerificationURL(s string) bool {
	if len(s) > maxChangeURL || !changeURLShape.MatchString(s) {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || ip.IsLoopback())
}

// plainText is s on one line, shown by GitHub as plain text, see [cleanName] and
// [escapeName]: it mentions no one, makes no link, image, formatting or HTML comment, and
// each line break in it is a space. An = is escaped too, since a line of them turns the
// line before it into a heading.
func plainText(s string) string {
	return strings.ReplaceAll(escapeName(cleanName(strings.Join(strings.Fields(s), " "))), "=", `\=`)
}

// verificationBody is the comment with the outcome v; newer is whether the pull request
// has commits that v did not check. GitHub shows each line break in a comment as one.
func verificationBody(v contracts.ChangeVerification, newer bool) string {
	link := func(text, address string) string { return " · [" + text + "](<" + address + ">)" }
	met := 0
	var criteria strings.Builder
	for _, c := range v.Criteria {
		sign := "✗ "
		if c.State == contracts.CriterionMet {
			sign = "✓ "
			met++
		}
		criteria.WriteString("\n" + sign + plainText(c.Text))
		for _, p := range c.Proof {
			criteria.WriteString(link(proofWords[p.Kind], p.URL))
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n**Verified: %d of %d criteria met**\n", verificationMark, met, len(v.Criteria))
	if newer {
		b.WriteString("Newer changes have not been verified.\n")
	}
	b.WriteString(criteria.String() + "\n\n")
	if len(v.LookAt) > 0 {
		b.WriteString("**Look at this before you merge**\n")
		for _, s := range v.LookAt {
			b.WriteString(plainText(s) + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("Checked on commit " + v.Version[:7] + link("Open in Qory", v.URL))
	return b.String()
}

// IsVerification is whether the App's bot, slug[bot], wrote c with [Client.KeepVerification].
func (c CommentRead) IsVerification(slug string) bool {
	return c.Bot && strings.EqualFold(c.Author, slug+"[bot]") && strings.HasPrefix(c.Body, verificationMark)
}

// KeepVerification makes the one comment with the outcome of a verification on the pull
// request number of the repository say v, which [CheckVerification] took, and whether the
// pull request has newer commits, and returns whether it changed the comment. It finds the
// comment by its mark and its author, the bot of the App with slug, and edits it when its
// text differs. When there is none, it posts the comment if post is true, and changes
// nothing otherwise. tok needs pull_requests: write, and p is the installation's [Pacer].
//
// Its errors are those of [Client.SubmitDraft]: a [*SubmitRefused] when a retry fails the
// same way, also with too_long for a comment over GitHub's limit; any other may pass, and
// a retry never posts a second comment.
func (c Client) KeepVerification(ctx context.Context, p *Pacer, tok, slug string, repository int64, number int, v contracts.ChangeVerification, newer, post bool) (bool, error) {
	body := verificationBody(v, newer)
	if n := utf8.RuneCountInString(body); n > maxCommentBody {
		return false, &SubmitRefused{Reason: ReasonTooLong, Fix: fixVerificationLong, Err: fmt.Errorf("the comment with the verification is %d characters; GitHub's limit is %d", n, maxCommentBody)}
	}
	issue := issueRef{repository: repository, number: int64(number)}
	failed := func(a *apiReply, what string) error { return submitFailed(a, what, false) }
	found, err := c.botComment(ctx, p, tok, slug, issue, func(body string) bool { return strings.HasPrefix(body, verificationMark) }, failed)
	if err != nil {
		return false, Scrubbed(err, tok)
	}
	what, method, path, status := "posting the comment with the verification", http.MethodPost, issue.path()+"/comments", http.StatusCreated
	switch {
	case found == nil && !post, found != nil && lineFeeds(found.Body) == body:
		return false, nil
	case found != nil:
		what, method, status = "editing the comment with the verification", http.MethodPatch, http.StatusOK
		path = issue.repoPath() + "/issues/comments/" + strconv.FormatInt(found.ID, 10)
	}
	a, err := c.send(ctx, p, false, what, method, path, tok, map[string]string{"body": body})
	if err == nil && a.status != status {
		err = failed(a, what)
	}
	return err == nil, Scrubbed(err, tok)
}
