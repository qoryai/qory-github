package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// TestEveryFixLineIsOneSentenceOfAtMost100Characters: each fix line, which starts the
// text of a refusal and the detail of its failure report, ends with a period and fits in
// 100 characters.
func TestEveryFixLineIsOneSentenceOfAtMost100Characters(t *testing.T) {
	for _, fix := range []string{FixNotInstalled, FixPermission, FixSuspended, FixAppForbidden, FixUnreachable, FixMoved, fixHeadGone, fixBaseGone, fixBranchGone, fixNoCommits, fixRunDescription, fixRunTitle, fixTitleStopped, fixTitleBlank, fixMarkerLine, fixPullBody, fixPullTitle, fixPullText, FixForgeRefused, FixGone, FixChangeKind, FixChangeData} {
		if n := utf8.RuneCountInString(fix); n > 100 || !strings.HasSuffix(fix, ".") || strings.Contains(fix, "\n") {
			t.Errorf("%d characters: %q", n, fix)
		}
	}
}

// TestOneLineCleansAndCuts: control characters, line breaks and runs of spaces become one
// space, a token, a bearer value and an address with a password are removed, and the line
// is cut at the limit without a trailing space or a broken character.
func TestOneLineCleansAndCuts(t *testing.T) {
	got := OneLine("a\nb\r\n\tc\x00d e  ghp_abcdefgh12345678 Bearer xyz98765 https://u:p@host/x ok", 1000)
	if want := "a b c d e [removed] [removed] [removed] ok"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got := OneLine(strings.Repeat("é ", 600), 1000); utf8.RuneCountInString(got) != 999 || !utf8.ValidString(got) || strings.HasSuffix(got, " ") {
		t.Errorf("%d characters", utf8.RuneCountInString(got))
	}
}

// TestTheChosenPullRequestIsTheOneWithTheHighestNumber: of the open pull requests from
// the branch, the one with the highest number is chosen.
func TestTheChosenPullRequestIsTheOneWithTheHighestNumber(t *testing.T) {
	pull := func(n int) ghPull { return ghPull{Number: n, State: "open"} }
	for _, tc := range []struct {
		pulls []ghPull
		want  int
	}{
		{[]ghPull{pull(1), pull(2)}, 2},
		{[]ghPull{pull(3), pull(2)}, 3},
		{[]ghPull{pull(9)}, 9},
	} {
		if got := chosenOf(tc.pulls); got.Number != tc.want {
			t.Errorf("%v: %d, want %d", tc.pulls, got.Number, tc.want)
		}
	}
}

// TestSubmitDraftStopsATitleOrATextThatBreaksTheRulesBeforeAnyRequest: SubmitDraft itself
// returns a refusal with the reason refused for a text with a marker line and for a title
// that the title rule stops, and sends nothing to GitHub.
func TestSubmitDraftStopsATitleOrATextThatBreaksTheRulesBeforeAnyRequest(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	for _, tc := range []struct{ name, title, text, fix string }{
		{"a marker line", "T", "a\n<!-- qory:end -->\nb", fixMarkerLine},
		{"a stopped character", "T\u202e", "D", fixTitleStopped},
		{"a blank title", " \u200d ", "D", fixTitleBlank},
	} {
		_, err := Client{API: srv.URL}.SubmitDraft(context.Background(), nil, "tok", Draft{Repository: Repository{Owner: "acme", Name: "widgets"}, App: "qory", Branch: "qory/wi_1", Base: "main", Title: tc.title, Description: tc.text})
		refused, ok := err.(*SubmitRefused)
		if !ok || refused.Reason != ReasonRefused || refused.Fix != tc.fix {
			t.Errorf("%s: %#v", tc.name, err)
		}
	}
	if requests != 0 {
		t.Errorf("%d requests reached GitHub", requests)
	}
}

// TestAnAnswerThatEchoesTheTokenDoesNotCarryItInTheRefusal: GitHub's message for a 400 has
// the token that was sent; the refusal's message, which the failure report's detail has,
// does not.
func TestAnAnswerThatEchoesTheTokenDoesNotCarryItInTheRefusal(t *testing.T) {
	const tok = "plain-token-value-1234"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"Bad credentials ` + tok + ` sent"}`))
	}))
	defer srv.Close()
	_, err := Client{API: srv.URL}.SubmitDraft(context.Background(), nil, tok, Draft{Repository: Repository{Owner: "acme", Name: "widgets"}, App: "qory", Branch: "qory/wi_1", Base: "main", Title: "T", Description: "D"})
	refused, ok := err.(*SubmitRefused)
	if !ok || refused.Reason != ReasonRefused || refused.Status != 400 || strings.Contains(refused.Message, tok) || !strings.Contains(refused.Detail(), "GitHub returned 400: Bad credentials [removed] sent") {
		t.Errorf("%#v", err)
	}
}

// TestOneLineRemovesACredentialThatALineBreakSplitsOrTheCutWouldHalve: the secret and the
// patterns are replaced before the forbidden characters become spaces and before the cut,
// so a token split by a line break is removed whole, and a token that starts before the
// boundary of the cut leaves no prefix of it.
func TestOneLineRemovesACredentialThatALineBreakSplitsOrTheCutWouldHalve(t *testing.T) {
	const plain = "a-plain-secret-value"
	pattern := "ghs_" + "AbCdEfGh1234567890"
	for _, tc := range []struct {
		name, in, want string
	}{
		{"the secret split by LF", "x " + plain[:7] + "\n" + plain[7:] + " y", "x [removed] y"},
		{"the secret split by CRLF and a tab", "x " + plain[:3] + "\r\n\t" + plain[3:] + " y", "x [removed] y"},
		{"a token split by LF", "x " + pattern[:6] + "\n" + pattern[6:] + " y", "x [removed] y"},
		{"a token split by U+2028", "x " + pattern[:9] + " " + pattern[9:] + " y", "x [removed] y"},
		{"a fine-grained token", "x github_pat_" + "AbCdEfGh1234567890" + " y", "x [removed] y"},
		{"two lines that no secret joins", "line one\nline two", "line one line two"},
	} {
		if got := OneLine(tc.in, 1000, plain); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	for _, token := range []string{pattern, plain} {
		for pad := 990; pad <= 1000; pad++ {
			got := OneLine(strings.Repeat("x", pad-1)+" "+token, 1000, plain)
			for i := 3; i <= len(token); i++ {
				if strings.Contains(got, token[:i]) {
					t.Fatalf("pad %d: the cut left %q of %q", pad, token[:i], token)
				}
			}
			if utf8.RuneCountInString(got) > 1000 {
				t.Fatalf("pad %d: %d characters", pad, utf8.RuneCountInString(got))
			}
		}
	}
}

// TestScrubbedKeepsWhatErrorsFindAndCleansTheText: the text has no secret, no credential,
// no line break and at most 2000 characters; errors.Is and errors.As find what they found;
// a refusal keeps its reason and fix and has a clean cause and message.
func TestScrubbedKeepsWhatErrorsFindAndCleansTheText(t *testing.T) {
	const secret = "a-plain-secret-value"
	cause := &answerError{what: "opening", status: 400, message: "bad\n" + secret[:5] + "\n" + secret[5:] + strings.Repeat(" long", 1000)}
	wrapped := Scrubbed(cause, secret)
	var found *answerError
	if !errors.As(wrapped, &found) || found != cause || strings.ContainsAny(wrapped.Error(), "\r\n") || strings.Contains(wrapped.Error(), secret[:5]) || utf8.RuneCountInString(wrapped.Error()) > 2000 {
		t.Errorf("%q", wrapped.Error())
	}
	if !errors.Is(Scrubbed(fmt.Errorf("x: %w", ErrNotInstalled), secret), ErrNotInstalled) || Scrubbed(nil, secret) != nil {
		t.Error("errors.Is no longer finds the error, or nil is not nil")
	}
	refused := Scrubbed(&SubmitRefused{Reason: ReasonRefused, Fix: FixForgeRefused, Err: cause, Status: 400, Message: "a " + secret + "\nb"}, secret)
	var r *SubmitRefused
	if !errors.As(refused, &r) || r.Reason != ReasonRefused || r.Fix != FixForgeRefused || r.Message != "a [removed] b" || strings.Contains(refused.Error(), secret[:5]) || !strings.HasPrefix(refused.Error(), FixForgeRefused+" ") {
		t.Errorf("%#v: %q", r, refused.Error())
	}
}

// TestEndedRefusalByTheLastCause: the reason of a repository whose retries ended is by
// the error of its last try: 5xx, 408, a rate limit, a timeout and a failed connection are
// unreachable; a 401, not_permitted; any other 4xx, and an answer that is no JSON,
// refused; a moved repository, target_gone; a refusal stays what it is.
func TestEndedRefusalByTheLastCause(t *testing.T) {
	answer := func(status int) error { return &answerError{what: "w", status: status, message: "m"} }
	limited := &answerError{what: "w", status: 403, message: "rate limit", limited: true}
	for _, tc := range []struct {
		name   string
		cause  error
		reason string
	}{
		{"500", answer(500), ReasonUnreachable},
		{"502", answer(502), ReasonUnreachable},
		{"408", answer(408), ReasonUnreachable},
		{"429", answer(429), ReasonUnreachable},
		{"a rate limit", limited, ReasonUnreachable},
		{"a timeout", context.DeadlineExceeded, ReasonUnreachable},
		{"a failed connection", fmt.Errorf("w: %w: %w", ErrTransport, errors.New("dial tcp: connection refused")), ReasonUnreachable},
		{"401", answer(401), ReasonNotPermitted},
		{"403 that is no rate limit", answer(403), ReasonNotPermitted},
		{"404", answer(404), ReasonNotPermitted},
		{"301, a moved repository", answer(301), ReasonTargetGone},
		{"308, a moved repository", answer(308), ReasonTargetGone},
		{"302, a redirect that is not followed", answer(302), ReasonRefused},
		{"307, a redirect that is not followed", answer(307), ReasonRefused},
		{"the redirect of a mint", errMintRedirected, ReasonRefused},
		{"an answer without a token", unreadableAt(201, "minting: GitHub answered without a token", nil), ReasonRefused},
		{"an expiry that is no time", unreadableAt(201, `minting: the expiry "x" is not a time`, errors.New("x")), ReasonRefused},
		{"a canceled call", context.Canceled, ReasonUnreachable},
		{"an error that is no answer and no failure to reach GitHub", errors.New("no private key"), ReasonRefused},
		{"400", answer(400), ReasonRefused},
		{"409", answer(409), ReasonRefused},
		{"422", answer(422), ReasonRefused},
		{"an unreadable answer", unreadable(200, "reading", errors.New("invalid character")), ReasonRefused},
		{"a refusal", &SubmitRefused{Reason: ReasonTooLong, Fix: fixRunTitle, Err: errors.New("x")}, ReasonTooLong},
	} {
		got := EndedRefusal(fmt.Errorf("%w (entry)", tc.cause))
		if got.Reason != tc.reason || got.Fix == "" || got.Detail() == "" {
			t.Errorf("%s: %s, want %s", tc.name, got.Reason, tc.reason)
		}
	}
}

// TestTheDetailOfAnEndedRefusalHasNoTokenThatTheMessageHas: the message of a 502 has the
// token after a word character (a prefix glued to it), a literal secret that is no
// pattern, and a line break; after Scrubbed with the secret, EndedRefusal and Detail,
// the detail has none of them, though EndedRefusal reads the answer through the error it
// wraps.
func TestTheDetailOfAnEndedRefusalHasNoTokenThatTheMessageHas(t *testing.T) {
	const plain = "a-plain-secret-value"
	const token = "ghs_AbCdEfGh1234567890"
	cause := &answerError{what: "w", status: 502, message: "bad creds for xx" + token + " and token_" + token + "\n" + plain[:6] + "\n" + plain[6:] + " end"}
	ended := EndedRefusal(fmt.Errorf("%w (change request)", Scrubbed(cause, plain)))
	detail := ended.Detail()
	if ended.Reason != ReasonUnreachable || strings.Contains(detail, "AbCdEf") || strings.Contains(detail, plain[:6]) || strings.Contains(detail, "secret") || !strings.HasSuffix(detail, "end") || strings.ContainsAny(detail, "\r\n") {
		t.Errorf("%s: %q", ended.Reason, detail)
	}
}

// TestACredentialIsRemovedInEveryShapeItTakes: each text has a credential in a shape that
// a line break, a zero-width character or a prefix may hide; the output has no part of it.
func TestACredentialIsRemovedInEveryShapeItTakes(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiIxMjM0In0.c2lnbmF0dXJl"
	for _, tc := range []struct {
		name, in string
		gone     []string
	}{
		{"a token after a word character", "xghs_AbCdEfGh1234567890 and token_ghs_AbCdEfGh1234567890", []string{"AbCdEfGh"}},
		{"a token with U+200C inside", "ghs_AbCd\u200cEfGh12345678", []string{"AbCd", "EfGh"}},
		{"a token with U+200D inside", "ghs_AbCd\u200dEfGh12345678", []string{"AbCd", "EfGh"}},
		{"a signed token split by line breaks", "eyJhbGciOiJSUzI1NiJ9.eyJpc3Mi\nOiIxMjM0In0.c2ln\nbmF0dXJl", []string{"OiIxMjM0", "bmF0dXJl", "hbGciOiJS"}},
		{"a signed token whole", jwt, []string{"hbGciOiJS", "c2lnbmF0"}},
		{"a bearer value split by a line break", "Bearer abc123\ndef456 done", []string{"abc123", "def456"}},
		{"a bearer value after a zero-width space", "bearer\u200bxyz98765", []string{"xyz98765"}},
		{"a bearer value after a line break", "bearer\nxyz98765", []string{"xyz98765"}},
		{"an authorization header with a scheme", "Authorization: Token abcdef12345 more", []string{"abcdef12345"}},
		{"an authorization header with a value", "authorization=abcdef12345", []string{"abcdef12345"}},
		{"an authorization header split", "Authori\nzation: Custom abcdef12345", []string{"abcdef12345"}},
		{"a basic value", "Basic dXNlcjpwYXNzd29yZA==", []string{"dXNlcjpw"}},
		{"a bearer value after a no-break space", "Bearer\u00a0xyz98765", []string{"xyz98765"}},
		{"a bearer value after an em space", "Bearer\u2003xyz98765", []string{"xyz98765"}},
		{"a basic value after a no-break space", "Basic\u00a0dXNlcjpwYXNzd29yZA==", []string{"dXNlcjpw"}},
		{"a basic value of 12 characters with padding", "Basic dXNlcjpwYQ==", []string{"dXNlcjpw"}},
		{"a basic value of 16 characters with a digit", "Basic dXNlcjpwYXNz12 ok", []string{"dXNlcjpw"}},
		{"a basic value of exactly 12 characters with a digit", "Basic abcdefghijk1 ok", []string{"abcdefghijk1"}},
		{"a bearer value of 8 characters with a digit", "Bearer abcdefg1 ok", []string{"abcdefg1"}},
		{"a bearer value of letters", "bearer abcdefghijklmnopqrstuvwxyz", []string{"abcdefgh"}},
		{"an authorization header with a no-break space", "Authorization:\u00a0Bearer\u00a0abcdef", []string{"abcdef"}},
		{"an authorization header with a known scheme", "authorization: basic secret", []string{"secret"}},
		{"an authorization header with a long word", "authorization: abcdefghijklmnopqrstuvwxyz", []string{"abcdefgh"}},
		{"a PEM block", "key -----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\nabcdefgh\n-----END RSA PRIVATE KEY----- after", []string{"MIIEow", "abcdefgh"}},
		{"a PEM block with no end", "key -----BEGIN PRIVATE KEY-----\nMIIEvgIBADANBg\nrest", []string{"MIIEvg", "rest"}},
		{"an address with a password", "see https://user:hunter2@example.com/x", []string{"hunter2"}},
	} {
		got := OneLine(tc.in, 1000)
		for _, part := range tc.gone {
			if strings.Contains(got, part) {
				t.Errorf("%s: %q has %q", tc.name, got, part)
			}
		}
		if !strings.Contains(got, "[removed]") || strings.ContainsFunc(got, LineStopped) {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}

// TestProseThatNamesACredentialSchemeStaysUnchanged: a text that only uses a word such as
// basic, bearer or authorization, or a constant with a token prefix in capitals, has no
// credential, and OneLine leaves it as it is.
func TestProseThatNamesACredentialSchemeStaysUnchanged(t *testing.T) {
	for _, in := range []string{
		"Basic authentication using username and password is not supported",
		"the basic permissions of the App",
		"Authorization: required for this request",
		"authorization is needed",
		"HIGHS_AND_LOWS_FLAG",
		"the bearer of this notice",
		"Basic HTTP is not enough",
		"Basic HTTP/1.1 is used",
		"Bearer 2024 release notes",
		"Basic 2024 pricing",
		"Basic Auth/OAuth2 tokens",
		"Basic account/v2 settings",
		"Basic auth-2024",
		"Basic OAuth2 flows",
		"Basic abcdefghij1 is short",
		"Bearer abcdef1 is short",
		"Bearer 2 minutes ago",
		"Bearer tokens are refused",
	} {
		if got := OneLine(in, 1000); got != in {
			t.Errorf("%q became %q", in, got)
		}
	}
}

// TestALongTextIsCutBeforeTheCredentialsAreFoundWithoutLeavingAPrefix: a text of megabytes
// is read to 64 KiB; a token that starts before that cut and ends after it leaves no
// prefix, and the work takes a fraction of a second.
func TestALongTextIsCutBeforeTheCredentialsAreFoundWithoutLeavingAPrefix(t *testing.T) {
	const token = "ghs_AbCdEfGh1234567890AbCdEfGh1234567890"
	for _, start := range []int{65500, 65530, 65533, 65535, 65536 - len("ghs_Ab")} {
		got := OneLine(strings.Repeat("\n", start)+token+strings.Repeat("x ", 1000), 1000)
		if strings.Contains(got, "ghs") || strings.Contains(got, "AbCd") {
			t.Errorf("start %d: %q", start, got)
		}
	}
	long := strings.Repeat("word ghs_AbCdEfGh1234567890 ", 1000000)
	began := time.Now()
	if got := OneLine(long, 1000); strings.Contains(got, "AbCd") || time.Since(began) > 2*time.Second {
		t.Errorf("%d characters in %v", len(long), time.Since(began))
	}
	if got := OneLine("é"+strings.Repeat("y", 70000), 1000); !utf8.ValidString(got) || len(got) != 1000+1 {
		t.Errorf("%d bytes", len(got))
	}
}

// TestAnUnreadableAnswerOfACallIsUnreadable: GitHub's answers to the installation lookup
// that are no JSON, or have no id or login, are [ErrUnreadableAnswer], as is a failure to
// reach GitHub [ErrTransport].
func TestAnUnreadableAnswerOfACallIsUnreadable(t *testing.T) {
	for _, body := range []string{`<html>Unicorn</html>`, `{"id":0}`, `{"id":42,"account":{"login":"bad name"}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		_, _, err := Client{API: srv.URL}.RepositoryInstallation(context.Background(), appID, key(t), Repository{Owner: "acme", Name: "widgets"})
		srv.Close()
		if !errors.Is(err, ErrUnreadableAnswer) || errors.Is(err, ErrTransport) || EndedRefusal(err).Reason != ReasonRefused {
			t.Errorf("%s: %v", body, err)
		}
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	api := srv.URL
	srv.Close()
	_, _, err := Client{API: api}.RepositoryInstallation(context.Background(), appID, key(t), Repository{Owner: "acme", Name: "widgets"})
	if !errors.Is(err, ErrTransport) || errors.Is(err, ErrUnreadableAnswer) || EndedRefusal(err).Reason != ReasonUnreachable {
		t.Errorf("%v", err)
	}
}

// TestAnAnswerCutDuringItsBodyIsUnreachableAndACompleteOneThatIsNoJSONIsForgeRefused:
// GitHub answers the installation lookup and the mint with the right status and starts
// the body, but the connection closes before it ends, or stays silent until the client's
// timeout. Each ends as [ReasonUnreachable] and wraps [ErrTransport]. A body that is
// complete but no JSON ends as [ReasonRefused].
func TestAnAnswerCutDuringItsBodyIsUnreachableAndACompleteOneThatIsNoJSONIsForgeRefused(t *testing.T) {
	repos, _ := ParseRepositories("acme/widgets")
	lookup := func(c Client) error {
		_, _, err := c.RepositoryInstallation(context.Background(), appID, key(t), Repository{Owner: "acme", Name: "widgets"})
		return err
	}
	mint := func(c Client) error {
		_, err := c.MintInstallationToken(context.Background(), Request{AppID: appID, Key: key(t), InstallationID: 7, Repositories: repos, Permissions: map[string]string{"pull_requests": "write"}})
		return err
	}
	for _, tc := range []struct {
		name string
		// body writes the answer to the call under test, its status and body.
		body   func(w http.ResponseWriter, r *http.Request)
		reason string
		cut    bool
	}{
		{"a body that ends early", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"id":4`))
		}, ReasonUnreachable, true},
		{"a body that stops until the timeout", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"id":4`))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}, ReasonUnreachable, true},
		{"a complete body that is no JSON", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`<html>Unicorn</html>`))
		}, ReasonRefused, false},
	} {
		for _, call := range []struct {
			name string
			run  func(Client) error
			// status is the status the call under test wants.
			status int
			// path is the path of its request that the body is cut for.
			path string
		}{
			{"the lookup", lookup, http.StatusOK, "/repos/acme/widgets/installation"},
			{"the mint", mint, http.StatusCreated, "/app/installations/7/access_tokens"},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/app/installations/7" && r.Method == http.MethodGet:
					w.Write([]byte(`{"account":{"login":"acme"}}`))
				case r.URL.Path == call.path:
					tc.body(&statusWriter{ResponseWriter: w, status: call.status}, r)
				default:
					http.NotFound(w, r)
				}
			}))
			c := Client{API: srv.URL, HTTP: &http.Client{Timeout: 300 * time.Millisecond}}
			err := call.run(c)
			srv.Close()
			ended := EndedRefusal(err)
			if err == nil || errors.Is(err, ErrTransport) != tc.cut || errors.Is(err, ErrUnreadableAnswer) == tc.cut || ended.Reason != tc.reason {
				t.Errorf("%s, %s: %v, %s", tc.name, call.name, err, ended.Reason)
			}
			if tc.cut && !strings.Contains(err.Error(), "the connection failed while GitHub's answer was read") {
				t.Errorf("%s, %s: %v", tc.name, call.name, err)
			}
		}
	}
}

// statusWriter writes status where the handler writes 200.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(int) { w.ResponseWriter.WriteHeader(w.status) }
func (w *statusWriter) Flush()          { w.ResponseWriter.(http.Flusher).Flush() }

// TestAnAnswerCutDuringItsBodyOfAPagedReadIsATransportFailure: GitHub answers 200 to a
// read of a page of the pull requests with a Content-Length that its body does not reach,
// so the connection closes before the body ends. The read is [ErrTransport], and never an
// unreadable answer.
func TestAnAnswerCutDuringItsBodyOfAPagedReadIsATransportFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`[{"number":4`))
	}))
	defer srv.Close()
	var out any
	_, err := Client{API: srv.URL}.get(context.Background(), (&fakeClock{}).pacer(), false, "reading", "/a", fakeToken, &out)
	if !errors.Is(err, ErrTransport) || errors.Is(err, ErrUnreadableAnswer) || EndedRefusal(err).Reason != ReasonUnreachable ||
		!strings.Contains(err.Error(), "the connection failed while GitHub's answer was read") {
		t.Errorf("%v", err)
	}
}

// TestARedirectOnTheInstallationLookupSaysTheRepositoryMovedOnlyFor301And308: the lookup
// of the repository's installation is [ErrNotInstalled] for a 404 and for any redirect,
// and also [ErrRepositoryMoved], with GitHub's status and message, for a 301 or 308.
func TestARedirectOnTheInstallationLookupSaysTheRepositoryMovedOnlyFor301And308(t *testing.T) {
	for _, tc := range []struct {
		status int
		moved  bool
	}{{301, true}, {308, true}, {302, false}, {307, false}, {404, false}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://api.github.com/repositories/1/installation")
			w.WriteHeader(tc.status)
			w.Write([]byte(`{"message":"Moved"}`))
		}))
		_, _, err := Client{API: srv.URL}.RepositoryInstallation(context.Background(), appID, key(t), Repository{Owner: "acme", Name: "widgets"})
		srv.Close()
		status, _ := AnswerOf(Scrubbed(err))
		if !errors.Is(err, ErrNotInstalled) || errors.Is(err, ErrRepositoryMoved) != tc.moved || (status == tc.status) != tc.moved {
			t.Errorf("%d: %v, status %d", tc.status, err, status)
		}
	}
}

// TestAMovedPullRequestRepositoryIsTargetGoneWithTheMovedFix: GitHub's 301 and 308 to a
// request of a change request are [ReasonTargetGone] with [FixMoved], with the answer's
// status and message in the detail, and never [ReasonNotPermitted].
func TestAMovedPullRequestRepositoryIsTargetGoneWithTheMovedFix(t *testing.T) {
	for _, status := range []int{301, 308} {
		a := &apiReply{status: status, body: []byte(`{"message":"Moved Permanently"}`)}
		err := submitFailed(a, "listing the pull requests", false)
		var refused *SubmitRefused
		if !errors.As(err, &refused) || refused.Reason != ReasonTargetGone || refused.Fix != FixMoved || refused.Status != status {
			t.Errorf("%d: %v", status, err)
		}
	}
}

// noDraftsAnswer is GitHub's 422 for a draft in a repository that cannot have one, as
// for a private repository on GitHub Free or GitHub Pro, as GitHub returns it.
const noDraftsAnswer = `{"message":"Draft pull requests are not supported in this repository.","documentation_url":"https://docs.github.com/rest/pulls/pulls#create-a-pull-request","status":"422"}`

// openedPull is GitHub's 201 for the pull request 7 of acme/widgets, a draft when draft.
func openedPull(draft bool) string {
	return fmt.Sprintf(`{"number":7,"html_url":"https://github.com/acme/widgets/pull/7","state":"open","draft":%t,"title":"T"}`, draft)
}

// postedDrafts submits a pull request from qory/wi_1 into main of acme/widgets, a draft
// when asDraft, to a GitHub that has no pull request from the branch and answers each
// request to open one with answer, by the request's draft. It returns the result, each
// request to open, in order, and the error.
func postedDrafts(t *testing.T, asDraft bool, answer func(draft bool) (int, string)) (DraftResult, []map[string]any, error) {
	t.Helper()
	var posted []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls":
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("the request to open: %v", err)
			}
			posted = append(posted, req)
			draft, _ := req["draft"].(bool)
			status, body := answer(draft)
			w.WriteHeader(status)
			w.Write([]byte(body))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	d := Draft{Repository: Repository{Owner: "acme", Name: "widgets"}, App: "qory", Branch: "qory/wi_1", Base: "main", Title: "T", Description: "D", AsDraft: asDraft}
	res, err := Client{API: srv.URL}.SubmitDraft(context.Background(), nil, "tok", d)
	return res, posted, err
}

// TestADraftThatTheRepositoryCannotHaveOpensAReadyPullRequest: GitHub returns 422 "Draft
// pull requests are not supported in this repository." for the draft, as the message or
// in the list of errors; the adapter sends the same request once more with draft
// false, and the result is the ready pull request, open, with the action opened.
func TestADraftThatTheRepositoryCannotHaveOpensAReadyPullRequest(t *testing.T) {
	listed := `{"message":"Validation Failed","errors":[{"resource":"PullRequest","code":"custom","message":"Draft pull requests are not supported in this repository."}]}`
	for _, refusal := range []string{noDraftsAnswer, listed} {
		res, posted, err := postedDrafts(t, true, func(draft bool) (int, string) {
			if draft {
				return 422, refusal
			}
			return 201, openedPull(false)
		})
		if err != nil {
			t.Fatalf("%s: %v", refusal, err)
		}
		if res != (DraftResult{Number: 7, URL: "https://github.com/acme/widgets/pull/7", Title: "T", State: DraftStateOpen, Action: DraftOpened}) {
			t.Errorf("%s: %+v", refusal, res)
		}
		if len(posted) != 2 || posted[0]["draft"] != true || posted[1]["draft"] != false {
			t.Fatalf("%s: the requests to open are %v", refusal, posted)
		}
		for _, k := range []string{"title", "body", "head", "base"} {
			if posted[1][k] != posted[0][k] {
				t.Errorf("%s: the second request's %s is %v, the first's %v", refusal, k, posted[1][k], posted[0][k])
			}
		}
	}
}

// TestADraftThatGitHubOpensIsOneRequest: GitHub opens the draft; the adapter sends one
// request, with draft true, and the result is the draft, with the action opened.
func TestADraftThatGitHubOpensIsOneRequest(t *testing.T) {
	res, posted, err := postedDrafts(t, true, func(draft bool) (int, string) { return 201, openedPull(draft) })
	if err != nil || res.State != DraftStateDraft || res.Action != DraftOpened {
		t.Errorf("%+v, %v", res, err)
	}
	if len(posted) != 1 || posted[0]["draft"] != true {
		t.Errorf("the requests to open are %v", posted)
	}
}

// TestAnotherValidationFailureOfADraftIsRefusedAfterOneRequest: GitHub returns a 422 with
// another message for the draft; the adapter sends no second request, and the draft is
// refused with GitHub's status and message.
func TestAnotherValidationFailureOfADraftIsRefusedAfterOneRequest(t *testing.T) {
	const other = `{"message":"Validation Failed","errors":[{"resource":"PullRequest","code":"custom","message":"Pull requests are not allowed for this repository."}]}`
	_, posted, err := postedDrafts(t, true, func(bool) (int, string) { return 422, other })
	var refused *SubmitRefused
	if !errors.As(err, &refused) || refused.Reason != ReasonRefused || refused.Fix != FixForgeRefused || refused.Status != 422 {
		t.Errorf("%#v", err)
	}
	if len(posted) != 1 {
		t.Errorf("%d requests to open", len(posted))
	}
}

// TestAFailureOfTheReadyPullRequestAfterTheDraftIsHandledAsAnyFailureToOpen: GitHub
// returns the 422 for the draft, then a failure for the ready pull request; the adapter
// sends no third request, and maps the second failure as for any request to open: a 422
// for a base branch that does not exist and a 403 are refused with their fix, a 500 may
// pass.
func TestAFailureOfTheReadyPullRequestAfterTheDraftIsHandledAsAnyFailureToOpen(t *testing.T) {
	for _, tc := range []struct {
		status      int
		body        string
		reason, fix string
		mayPass     bool
	}{
		{422, `{"message":"Validation Failed","errors":[{"resource":"PullRequest","field":"base","code":"invalid"}]}`, ReasonRefused, fixBaseGone, false},
		{422, noDraftsAnswer, ReasonRefused, FixForgeRefused, false},
		{403, `{"message":"Resource not accessible by integration"}`, ReasonNotPermitted, FixPermission, false},
		{500, `{"message":"Server Error"}`, "", "", true},
	} {
		_, posted, err := postedDrafts(t, true, func(draft bool) (int, string) {
			if draft {
				return 422, noDraftsAnswer
			}
			return tc.status, tc.body
		})
		if len(posted) != 2 {
			t.Errorf("%d %s: %d requests to open", tc.status, tc.body, len(posted))
		}
		var refused *SubmitRefused
		switch {
		case tc.mayPass:
			if err == nil || errors.As(err, &refused) {
				t.Errorf("%d: %#v", tc.status, err)
			}
			if status, _ := AnswerOf(err); status != tc.status {
				t.Errorf("%d: the status of the error is %d", tc.status, status)
			}
		case !errors.As(err, &refused) || refused.Reason != tc.reason || refused.Fix != tc.fix || refused.Status != tc.status:
			t.Errorf("%d %s: %#v", tc.status, tc.body, err)
		}
	}
}

// TestAReadyPullRequestThatGetsTheDraftRefusalIsRefusedAfterOneRequest: the entry asks
// for no draft, and GitHub returns the 422 that the repository cannot have draft pull
// requests; the adapter sends no second request, and refuses the pull request.
func TestAReadyPullRequestThatGetsTheDraftRefusalIsRefusedAfterOneRequest(t *testing.T) {
	_, posted, err := postedDrafts(t, false, func(bool) (int, string) { return 422, noDraftsAnswer })
	var refused *SubmitRefused
	if !errors.As(err, &refused) || refused.Reason != ReasonRefused || refused.Fix != FixForgeRefused || refused.Status != 422 {
		t.Errorf("%#v", err)
	}
	if len(posted) != 1 || posted[0]["draft"] != false {
		t.Errorf("the requests to open are %v", posted)
	}
}

// existsAnswer is GitHub's 422 that a pull request from qory/wi_1 exists already.
const existsAnswer = `{"message":"Validation Failed","errors":[{"resource":"PullRequest","code":"custom","message":"A pull request already exists for acme:qory/wi_1."}]}`

// pullOn is pull request 7 from qory/wi_1 of acme/widgets into main, opened by login of
// type kind, as GitHub writes it.
func pullOn(login, kind string) string {
	return `{"number":7,"html_url":"https://github.com/acme/widgets/pull/7","state":"open","draft":true,"title":"T","body":null,"user":{"login":"` + login + `","type":"` + kind + `"},"head":{"ref":"qory/wi_1","sha":"0123456789abcdef0123456789abcdef01234567","repo":{"full_name":"acme/widgets"}},"base":{"ref":"main"}}`
}

// existsServer answers the listings of the branch's open pull requests with lists, in
// order, the requests to open with opens, in order, the read of pull request 7 with
// pull, and its update with 200, and counts the updates.
func existsServer(t *testing.T, lists []string, opens []int, pull string, patched *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls" && len(lists) > 0:
			io.WriteString(w, lists[0])
			lists = lists[1:]
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls" && len(opens) > 0:
			status := opens[0]
			opens = opens[1:]
			w.WriteHeader(status)
			if status == 422 {
				io.WriteString(w, existsAnswer)
			} else {
				io.WriteString(w, `{"message":"Bad Gateway"}`)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/7":
			io.WriteString(w, pull)
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/widgets/pulls/7":
			*patched++
			io.WriteString(w, pull)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestAPullRequestThatExistsAlreadyIsTriedAgainUnlessItIsAnothers: the App's request to
// open fails with a 502 though GitHub opened the pull request, which the next listing
// misses; the next request to open gets the 422 that it exists, and the listing after
// it has the App's, so the call may pass; the next call finds and updates it. A 422 when
// the listing has neither the App's nor another's may pass too. A 422 when the listing
// has a person's pull request into main, and none of the App's, is refused with the fix
// alone, and nothing is written to it.
func TestAPullRequestThatExistsAlreadyIsTriedAgainUnlessItIsAnothers(t *testing.T) {
	d := Draft{Repository: Repository{Owner: "acme", Name: "widgets"}, App: "qory", Branch: "qory/wi_1", Base: "main", Title: "T", Description: "D", AsDraft: true}
	ctx := context.Background()
	var refused *SubmitRefused
	patched := 0
	app := pullOn("qory[bot]", "Bot")
	c := Client{API: existsServer(t, []string{`[]`, `[]`, `[` + app + `]`, `[` + app + `]`}, []int{502, 422}, app, &patched).URL}
	for try := 1; try <= 2; try++ {
		if _, err := c.SubmitDraft(ctx, nil, "tok", d); err == nil || errors.As(err, &refused) {
			t.Fatalf("try %d: %#v", try, err)
		}
	}
	if res, err := c.SubmitDraft(ctx, nil, "tok", d); err != nil || res.Number != 7 || res.Action != DraftUpdated || patched != 1 {
		t.Errorf("the third try: %+v, %v, %d updates", res, err, patched)
	}
	c = Client{API: existsServer(t, []string{`[]`, `[]`}, []int{422}, "", &patched).URL}
	if _, err := c.SubmitDraft(ctx, nil, "tok", d); errors.As(err, &refused) {
		t.Errorf("none found: %#v", err)
	} else if status, _ := AnswerOf(err); status != 422 {
		t.Errorf("none found: the status is %d", status)
	}
	patched = 0
	dana := pullOn("dana", "User")
	c = Client{API: existsServer(t, []string{`[` + dana + `]`, `[` + dana + `]`}, []int{422}, dana, &patched).URL}
	_, err := c.SubmitDraft(ctx, nil, "tok", d)
	const want = "Another pull request is open on branch qory/wi_1. Close it, then run the stage again."
	if !errors.As(err, &refused) || refused.Reason != ReasonRefused || refused.Detail() != want || patched != 0 {
		t.Errorf("a person's: %#v, %d updates", err, patched)
	}
}

// TestSubmitDraftReturnsTheHeadCommitGitHubAnswers: the head commit in GitHub's answer,
// to the request that opens the pull request or to the read of one that is kept, is the
// result's HeadSHA; an answer with no commit's id there leaves it empty.
func TestSubmitDraftReturnsTheHeadCommitGitHubAnswers(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, c := range []struct{ head, want string }{{`{"ref":"qory/wi_1","sha":"` + sha + `"}`, sha}, {`{"ref":"qory/wi_1","sha":"main"}`, ""}, {`{"ref":"qory/wi_1"}`, ""}} {
		res, _, err := postedDrafts(t, false, func(bool) (int, string) {
			return 201, `{"number":7,"html_url":"https://github.com/acme/widgets/pull/7","state":"open","title":"T","head":` + c.head + `}`
		})
		if err != nil || res.HeadSHA != c.want {
			t.Errorf("opened, head %s: %+v, %v", c.head, res, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/widgets/pulls/7" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(`{"number":7,"html_url":"https://github.com/acme/widgets/pull/7","state":"closed","merged":true,"title":"T","user":{"login":"qory[bot]","type":"Bot"},"head":{"ref":"qory/wi_1","sha":"` + sha + `","repo":{"full_name":"acme/widgets"}}}`))
	}))
	defer srv.Close()
	d := Draft{Repository: Repository{Owner: "acme", Name: "widgets"}, App: "qory", Branch: "qory/wi_1", Base: "main", Title: "T", Description: "D", Number: 7}
	res, err := Client{API: srv.URL}.SubmitDraft(context.Background(), nil, "tok", d)
	if err != nil || res.Action != DraftKept || res.HeadSHA != sha {
		t.Errorf("kept: %+v, %v", res, err)
	}
}

// TestMoveDraftReadsGraphQLsAnswer: moveDraft sends the mutation of the state asked for
// with the pull request's node id, and reads GraphQL's answer. A pull request in the
// state asked for is moved, and one in the other state is not, with no error. The words
// of the draft refusal are no error only for the mutation to a draft. FORBIDDEN and
// NOT_FOUND are not_permitted, UNPROCESSABLE refused, and a 403 not_permitted, as for
// REST. RATE_LIMITED is sent again up to 5 times; when it holds, and for an untyped
// error, another type and a 502, the error may pass, and when the retries of the entry
// end it is reported as unreachable. An answer without isDraft, and a pull request
// without a node id, are refused at once; the second sends nothing.
func TestMoveDraftReadsGraphQLsAnswer(t *testing.T) {
	noDrafts := `{"data":{"moved":null},"errors":[{"type":"UNPROCESSABLE","message":"Draft pull requests are not supported in this repository."}]}`
	limited := `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`
	ready := `{"data":{"moved":{"pullRequest":{"isDraft":false}}}}`
	for _, tc := range []struct {
		name, node  string
		draft       bool
		status      int
		bodies      []string
		moved       bool
		reason, fix string
		requests    int
	}{
		{"ready", "PR_1", false, 200, []string{ready}, true, "", "", 1},
		{"to a draft", "PR_1", true, 200, []string{`{"data":{"moved":{"pullRequest":{"isDraft":true}}}}`}, true, "", "", 1},
		{"still a draft", "PR_1", false, 200, []string{`{"data":{"moved":{"pullRequest":{"isDraft":true}}}}`}, false, "", "", 1},
		{"no drafts, to a draft", "PR_1", true, 200, []string{noDrafts}, false, "", "", 1},
		{"no drafts, ready", "PR_1", false, 200, []string{noDrafts}, false, ReasonRefused, FixForgeRefused, 1},
		{"forbidden", "PR_1", false, 200, []string{`{"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}]}`}, false, ReasonNotPermitted, FixPermission, 1},
		{"not found", "PR_1", true, 200, []string{`{"errors":[{"type":"NOT_FOUND","message":"Could not resolve to a node"}]}`}, false, ReasonNotPermitted, FixNotInstalled, 1},
		{"rate limited once", "PR_1", false, 200, []string{limited, ready}, true, "", "", 2},
		{"rate limited on every try", "PR_1", false, 200, []string{limited}, false, ReasonUnreachable, FixUnreachable, limitedTries},
		{"untyped", "PR_1", false, 200, []string{`{"errors":[{"message":"Something went wrong"}]}`}, false, ReasonUnreachable, FixUnreachable, 1},
		{"another type", "PR_1", false, 200, []string{`{"errors":[{"type":"SERVICE_UNAVAILABLE","message":"Try again later"}]}`}, false, ReasonUnreachable, FixUnreachable, 1},
		{"502", "PR_1", false, 502, []string{`{"message":"Bad Gateway"}`}, false, ReasonUnreachable, FixUnreachable, 1},
		{"403", "PR_1", false, 403, []string{`{"message":"Resource not accessible by integration"}`}, false, ReasonNotPermitted, FixPermission, 1},
		{"no isDraft", "PR_1", false, 200, []string{`{"data":{"moved":{"pullRequest":{}}}}`}, false, ReasonRefused, fixUnreadable, 1},
		{"no node id", "", false, 200, []string{`{}`}, false, ReasonRefused, fixUnreadable, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if r.Method == http.MethodPost && r.URL.Path == "/graphql" {
					asked = append(asked, body)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.bodies[min(len(asked), len(tc.bodies))-1])
			}))
			defer srv.Close()
			p := &Pacer{Sleep: func(context.Context, time.Duration) error { return nil }}
			moved, err := Client{API: srv.URL}.moveDraft(context.Background(), p, "tok", tc.node, tc.draft)
			if len(asked) != tc.requests {
				t.Fatalf("%d requests", len(asked))
			}
			for _, a := range asked {
				query, _ := a["query"].(string)
				vars, _ := a["variables"].(map[string]any)
				if want := map[bool]string{false: "markPullRequestReadyForReview", true: "convertPullRequestToDraft"}[tc.draft]; !strings.Contains(query, want) || vars["id"] != tc.node {
					t.Errorf("the request is %v", a)
				}
			}
			if tc.reason == "" {
				if err != nil || moved != tc.moved {
					t.Errorf("moved %v, %v", moved, err)
				}
				return
			}
			var refused *SubmitRefused
			if tc.reason == ReasonUnreachable {
				if err == nil || errors.As(err, &refused) {
					t.Fatalf("the error may pass, and is %#v", err)
				}
				refused = EndedRefusal(Scrubbed(err, "tok"))
			} else if !errors.As(err, &refused) {
				t.Fatalf("%#v", err)
			}
			if refused.Reason != tc.reason || refused.Fix != tc.fix || strings.Contains(refused.Detail(), "returned 200") {
				t.Errorf("%s %q: %v", refused.Reason, refused.Detail(), err)
			}
		})
	}
}
