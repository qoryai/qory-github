package github

import (
	"bufio"
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MintLogToken requests from GitHub a token for the installation installation that reads
// the logs of GitHub Actions in the repository whose id is repository, and nothing more:
// actions read, see [Watch.FailedLog]. It is not the token of [WatchTokens], since an
// installation that has not granted actions would then get no token to watch with. For
// such an installation GitHub answers 422, which wraps [ErrRepositoryRefused], or mints a
// token without the permission, which is an error too. It keeps nothing.
func (c Client) MintLogToken(ctx context.Context, appID string, key *rsa.PrivateKey, installation, repository int64) (InstallationToken, error) {
	t, err := c.MintInstallationToken(ctx, Request{AppID: appID, Key: key, InstallationID: installation, RepositoryIDs: []int64{repository}, Permissions: map[string]string{"actions": "read"}})
	if err != nil {
		return InstallationToken{}, err
	}
	if t.Permissions != nil && t.Permissions["actions"] == "" {
		return InstallationToken{}, errors.New("the installation has not granted the App's Actions permission, so no log is read")
	}
	return t, nil
}

// FailedCheck is a failed check of a commit, as [Watch.Checks] reads it: the name of the
// check run or the context of the commit status, and for a check run its id and the slug
// of the App that made it.
type FailedCheck struct {
	Name string `json:"name"`
	ID   int64  `json:"id,omitempty"`
	App  string `json:"app,omitempty"`
}

// actionsApp is the slug of GitHub Actions, the one App whose check runs have a log on
// GitHub: the id of its check run is the id of the job.
const actionsApp = "github-actions"

// HasLog is whether the check is a job of GitHub Actions, whose log [Watch.FailedLog]
// reads.
func (c FailedCheck) HasLog() bool { return c.App == actionsApp && c.ID > 0 }

const (
	// logTimeout is how long the download of a log may take.
	logTimeout = 30 * time.Second
	// maxLogRead is the most bytes of a log that are read, 64 MiB. A log whose failed
	// step ends after them is an error.
	maxLogRead = 64 << 20
)

// logHost is a host that GitHub's answer may send the download of a log to: the two that
// GitHub's documentation of runners lists for logs and says stay constant.
var logHost = regexp.MustCompile(`^(?:[a-z0-9]+\.blob\.core\.windows\.net|results-receiver\.actions\.githubusercontent\.com)$`)

// FailedLog reads the output of the step that made the job of check fail, with token,
// see [Client.MintLogToken], in place of the watch's token. It is the first failed step
// of the job, GET /repos/{owner}/{repo}/actions/jobs/{id}, and its lines of the job's log,
// GET /repos/{owner}/{repo}/actions/jobs/{id}/logs, as [stepOutput] finds them, at most
// the characters that the contract's body has.
//
// GitHub answers the second request with a redirect to a signed address. FailedLog
// follows it once, without the token, over https and to a [logHost] alone. The address is
// a secret: no error contains it.
//
// It is an error when there is no such output: a check of another App, a job with no
// failed step, such as one that never started, or a log that GitHub no longer has.
func (w Watch) FailedLog(ctx context.Context, token InstallationToken, check FailedCheck) (string, error) {
	const (
		reading     = "reading the job of a failed check"
		downloading = "reading the log of a failed check"
	)
	w.Token = WatchToken{InstallationToken: token}
	repo, err := w.repoPath(reading)
	if err != nil {
		return "", err
	}
	if !check.HasLog() {
		return "", errors.New(reading + ": the check is not a job of GitHub Actions")
	}
	path := repo + "/actions/jobs/" + strconv.FormatInt(check.ID, 10)
	var job struct {
		Steps []jobStep `json:"steps"`
	}
	if err := w.readOne(ctx, reading, path, &job); err != nil {
		return "", err
	}
	i := slices.IndexFunc(job.Steps, func(s jobStep) bool { return slices.Contains(failedConclusions, s.Conclusion) })
	if i < 0 || job.Steps[i].StartedAt.IsZero() || job.Steps[i].CompletedAt.IsZero() {
		return "", errors.New(reading + ": the job has no failed step")
	}
	a, err := w.read(ctx, downloading, path+"/logs")
	if err != nil {
		return "", err
	}
	if a.status != http.StatusFound {
		return "", Scrubbed(a.err(downloading), token.Token)
	}
	body, err := w.Client.openLog(ctx, downloading, a.header.Get("Location"))
	if err != nil {
		return "", err
	}
	defer body.Close()
	out, err := stepOutput(body, job.Steps[i], maxLogRead, contractLimits().body)
	if err != nil {
		return "", fmt.Errorf("%s: %w", downloading, err)
	}
	return out, nil
}

// openLog requests the log at the signed address, with no credential, and returns its
// body, which the caller closes. The whole download has [logTimeout].
func (c Client) openLog(ctx context.Context, what, address string) (io.ReadCloser, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.User != nil || !logHost.MatchString(u.Host) {
		return nil, errors.New(what + ": GitHub's redirect is not to a known https address of logs, so it is not followed")
	}
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		cancel()
		return nil, errors.New(what + ": the request could not be made")
	}
	req.Header.Set("User-Agent", c.userAgent())
	var hc http.Client
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%s: the download failed: %w", what, unsent(err, u.EscapedPath()))
	}
	body := &logBody{ReadCloser: resp.Body, cancel: cancel}
	if resp.StatusCode != http.StatusOK {
		body.Close()
		return nil, fmt.Errorf("%s: the download was answered with %d", what, resp.StatusCode)
	}
	return body, nil
}

// logBody is the body of a log, whose Close ends the time limit of the download too.
type logBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *logBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

// jobStep is a step of a job as GitHub returns it. Its times are cut to whole seconds.
type jobStep struct {
	Conclusion  string    `json:"conclusion"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

// The lines of a job's log, after the time stamp, that show where a step starts and ends.
const (
	// stepHeader starts the first line of a step that runs a command or an action.
	stepHeader = "##[group]Run "
	// postHeader is the first line of a post step.
	postHeader = "Post job cleanup."
	// errorLine starts a line with an error, which the last line of a failed step is.
	errorLine = "##[error]"
)

// colourCode is a terminal's control sequence, such as the one that sets a colour.
var colourCode = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

// stepOutput is the output of the failed step in the log of its job: the last chars
// characters up to the end of the step, without time stamps, colour codes and U+0000. It
// reads at most most bytes of the log.
//
// The log does not name its steps, so the step is found by its times. They are whole
// seconds, so the first and the last second can have lines of other steps too:
//   - in the first second, the step starts at the last line that is a [stepHeader];
//   - in the last second, the step ends at the last [errorLine], and at the latest where
//     another step starts directly after one.
//
// shortcut: when a step fails within the second it started in, directly after another
// step's error, the other step's output is returned. Replace it when GitHub's log names
// its steps.
func stepOutput(log io.Reader, step jobStep, most int64, chars int) (string, error) {
	limited := &io.LimitedReader{R: log, N: most}
	lines := bufio.NewReader(limited)
	// kept is the output up to the last error, and rest what follows it. isError is
	// whether the line before is an error.
	var kept, rest []byte
	var at time.Time
	var isError bool
	for {
		line, err := lines.ReadString('\n')
		if err != nil && err != io.EOF {
			return "", fmt.Errorf("the download failed: %w", err)
		}
		if err == io.EOF && limited.N <= 0 {
			return "", fmt.Errorf("the failed step does not end in the first %d bytes", most)
		}
		// A line without a time stamp continues the line before.
		stamp, text, _ := strings.Cut(line, " ")
		t, notStamp := time.Parse(time.RFC3339, stamp)
		if notStamp == nil {
			at = t
		} else {
			text = line
		}
		if !at.Before(step.CompletedAt.Add(time.Second)) {
			break
		}
		if !at.Before(step.StartedAt) {
			if notStamp == nil {
				header := strings.HasPrefix(text, stepHeader)
				if isError && !at.Before(step.CompletedAt) && (header || strings.TrimSpace(text) == postHeader) {
					break
				}
				if header && at.Before(step.StartedAt.Add(time.Second)) {
					kept, rest = nil, nil
				}
				isError = strings.HasPrefix(text, errorLine)
			}
			text = withoutNUL(colourCode.ReplaceAllString(strings.ToValidUTF8(text, ""), ""))
			rest = keepEnd(append(rest, text...), chars)
			if isError {
				kept = keepEnd(append(kept, rest...), chars)
				rest = rest[:0]
			}
		}
		if err == io.EOF {
			break
		}
	}
	if len(kept) == 0 {
		return "", errors.New("the end of the failed step is not in the log")
	}
	return lastChars(strings.TrimRight(string(kept), "\r\n"), chars), nil
}

// keepEnd is b, or its end once b is twice as long as chars characters can be, so a long
// output is copied seldom. The end may start inside a character, before the last chars.
func keepEnd(b []byte, chars int) []byte {
	most := chars * utf8.UTFMax
	if len(b) <= 2*most {
		return b
	}
	return append(b[:0], b[len(b)-most:]...)
}

// lastChars is the last n characters of s.
func lastChars(s string, n int) string {
	start := len(s)
	for ; n > 0 && start > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:start])
		start -= size
	}
	return s[start:]
}
