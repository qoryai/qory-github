package github

import (
	"strings"
	"testing"

	"github.com/qoryai/integrations/contracts"
)

// TestTheCommentWithTheVerification writes the whole comment: a criterion with two proofs,
// one that is not met, one with no proof, whose line has no link, and the sentences to look
// at.
func TestTheCommentWithTheVerification(t *testing.T) {
	v := contracts.ChangeVerification{
		Version: "6eaefe6" + strings.Repeat("0", 33), URL: "https://qory.example/work/42",
		Criteria: []contracts.VerifiedCriterion{
			{Text: "The page\r\nloads", State: contracts.CriterionMet, Proof: []contracts.CriterionProof{{URL: "https://qory.example/a", Kind: contracts.ProofRecord}, {URL: "https://qory.example/b", Kind: contracts.ProofPicture}}},
			{Text: "The link opens the right page", State: contracts.CriterionNotMet, Proof: []contracts.CriterionProof{{URL: "http://127.0.0.1:4000/c(1)", Kind: contracts.ProofFilm}}},
			{Text: "The total is right", State: contracts.CriterionNotMet},
		},
		LookAt: []string{"Reminders are turned off", "Payments"},
	}
	if err := CheckVerification(v); err != nil {
		t.Fatal(err)
	}
	want := `<!-- qory:verification -->
**Verified: 1 of 3 criteria met**
Newer changes have not been verified.

✓ The page loads · [proof](<https://qory.example/a>) · [picture](<https://qory.example/b>)
✗ The link opens the right page · [film](<http://127.0.0.1:4000/c(1)>)
✗ The total is right

**Look at this before you merge**
Reminders are turned off
Payments

Checked on commit 6eaefe6 · [Open in Qory](<https://qory.example/work/42>)`
	if got := verificationBody(v, true); got != want {
		t.Errorf("the comment is\n%s\nwant\n%s", got, want)
	}
}

// TestTheTextsOfTheVerificationArePlain: a text from outside makes no mention, link,
// image, HTML, heading, reference or mark, and stays on one line. What GitHub shows is the
// text: a backslash and a zero-width space do not show.
func TestTheTextsOfTheVerificationArePlain(t *testing.T) {
	for in, want := range map[string]string{
		"Next.js 16.5.3":                    "Next.~js 16.~5.~3",
		"@acme/team and #12, acme/app#3":    `@~acme/~team and #~12, acme/~app#~3`,
		"![x](https://a.example)":           `\!\[x\]\(https:~/~/~a.~example\)`,
		"</p><!-- qory:verification -->":    `\</~p\>\<\!\-~\-~ qory:~verification \-~\-~\>`,
		"one\n\n# two\n<!-- x\u2028- three": `one #~ two \<\!\-~\-~ x \-~ three`,
		"===":                               `\=\=\=`,
		"    code":                          "code",
		"see 0123456789abcdef":              "see 012345~6789ab~cdef",
	} {
		// ~ stands for a zero-width space and for the backslash before a . or a -.
		got := strings.NewReplacer(`\.`+zeroWidthSpace, ".~", `\_`+zeroWidthSpace, "_~", zeroWidthSpace, "~").Replace(plainText(in))
		if got != want {
			t.Errorf("plainText(%q) is %q, want %q", in, got, want)
		}
	}
}
