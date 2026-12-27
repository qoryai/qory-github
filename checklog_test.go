package github

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// signedLog is the signed address GitHub redirects the download of a log to, and
// logSignature the part of it that no error may contain.
const (
	logSignature = "sig=mustnotleak"
	signedLog    = "https://results1.blob.core.windows.net/logs/job.txt?se=2026-12-08&" + logSignature
)

// jobJSON is a job whose third step failed, with post steps after it, and jobLog its
// log: the second step ends and the third starts in one second, and the third ends and the
// post steps run in another.
const (
	jobJSON = `{"id":501,"steps":[
{"number":1,"name":"Set up job","conclusion":"success","started_at":"2026-12-08T12:00:00Z","completed_at":"2026-12-08T12:00:01Z"},
{"number":2,"name":"Build","conclusion":"success","started_at":"2026-12-08T12:00:01Z","completed_at":"2026-12-08T12:00:02Z"},
{"number":3,"name":"Test","conclusion":"failure","started_at":"2026-12-08T12:00:02Z","completed_at":"2026-12-08T12:00:09Z"},
{"number":4,"name":"Report","conclusion":"failure","started_at":"2026-12-08T12:00:09Z","completed_at":"2026-12-08T12:00:09Z"},
{"number":5,"name":"Post Run example/checkout","conclusion":"success","started_at":"2026-12-08T12:00:09Z","completed_at":"2026-12-08T12:00:10Z"}]}`

	jobLog = "\ufeff2026-12-08T12:00:00.1000000Z Current runner version\n" +
		"2026-12-08T12:00:01.2000000Z ##[group]Run make build\n" +
		"2026-12-08T12:00:02.1000000Z built\n" +
		"2026-12-08T12:00:02.2000000Z ##[group]Run make test\n" +
		"2026-12-08T12:00:02.3000000Z \x1b[36;1mmake test\x1b[0m\n" +
		"2026-12-08T12:00:02.4000000Z ##[endgroup]\n" +
		"2026-12-08T12:00:04.0000000Z ##[error]total_test.txt:3: a warning in the middle\n" +
		"2026-12-08T12:00:05.0000000Z \x1b[31mFAIL\x1b[0m TestTotal\x00\n" +
		"  want 3, got 2\n" +
		"2026-12-08T12:00:09.1000000Z ##[error]Process completed with exit code 1.\n" +
		"2026-12-08T12:00:09.2000000Z ##[group]Run make report\n" +
		"2026-12-08T12:00:09.3000000Z ##[error]No report was found.\n" +
		"2026-12-08T12:00:09.4000000Z Post job cleanup.\n" +
		"2026-12-08T12:00:10.0000000Z Cleaning up orphan processes\n"

	failedOutput = "##[group]Run make test\nmake test\n##[endgroup]\n" +
		"##[error]total_test.txt:3: a warning in the middle\nFAIL TestTotal\n  want 3, got 2\n" +
		"##[error]Process completed with exit code 1."
)

// fakeLogHost is the host of the logs: it answers each request with status, location and
// body, and records the requests it receives.
type fakeLogHost struct {
	status         int
	location, body string
	mu             sync.Mutex
	asked          []*http.Request
}

func (f *fakeLogHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, r)
	if f.location != "" {
		w.Header().Set("Location", f.location)
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
	io.WriteString(w, f.body)
}

// logsOn is a [Watch] of octo/app on a fake GitHub that answers the job 501 with job and
// its log with redirect, whose client reaches every other host at f.
func logsOn(t *testing.T, f *fakeLogHost, job string, redirect watchReply) (Watch, *fakeWatchAPI) {
	t.Helper()
	w, api := watchOn(t, map[string]watchReply{
		"/repos/octo/app/actions/jobs/501":      {body: job},
		"/repos/octo/app/actions/jobs/501/logs": redirect,
	})
	w.Token.Token = "ghs_thewatchtoken"
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	w.Client.HTTP = &http.Client{Transport: &http.Transport{
		// The certificate of the test server is for example.com.
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "example.com"},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != strings.TrimPrefix(api.url, "http://") {
				addr = srv.Listener.Addr().String()
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
	return w, api
}

var (
	logToken  = InstallationToken{Token: fakeToken}
	actionJob = FailedCheck{ID: 501, App: "github-actions"}
	toLog     = watchReply{status: http.StatusFound, location: signedLog}
)

// TestTheLogOfAFailedCheckIsTheOutputOfTheStepThatFailed: the first failed step's lines
// are cut out, from its first line to its last error, without time stamps, colour codes
// and U+0000. GitHub gets the log's token, and the host of the logs gets no credential.
func TestTheLogOfAFailedCheckIsTheOutputOfTheStepThatFailed(t *testing.T) {
	f := &fakeLogHost{body: jobLog}
	w, api := logsOn(t, f, jobJSON, toLog)
	got, err := w.FailedLog(context.Background(), logToken, actionJob)
	if err != nil || got != failedOutput {
		t.Fatalf("%v\n%q, want\n%q", err, got, failedOutput)
	}
	for _, auth := range api.auth {
		if auth != "Bearer "+fakeToken {
			t.Errorf("GitHub got the Authorization %q", auth)
		}
	}
	if len(f.asked) != 1 || f.asked[0].Host != "results1.blob.core.windows.net" || !strings.HasSuffix(f.asked[0].RequestURI, logSignature) {
		t.Fatalf("the host of the logs got %d requests", len(f.asked))
	}
	for name, values := range f.asked[0].Header {
		if name == "Authorization" || name == "Cookie" || name == "Referer" || strings.Contains(strings.Join(values, " "), fakeToken) {
			t.Errorf("the host of the logs got the header %s", name)
		}
	}
}

// TestAStepIsCutOutOfTheLogByItsTimes: the step runs from 12:00:02 to 12:00:09, in whole
// seconds. Each case has the lines of the log, their times after 12:00:, and the output.
func TestAStepIsCutOutOfTheLogByItsTimes(t *testing.T) {
	step := jobStep{StartedAt: time.Date(2026, 12, 8, 12, 0, 2, 0, time.UTC), CompletedAt: time.Date(2026, 12, 8, 12, 0, 9, 0, time.UTC)}
	for _, tc := range []struct {
		name        string
		lines, want []string
	}{
		{"an error before a group in the middle",
			[]string{"02.2 ##[group]Run make test", "04.0 ##[error]a warning", "04.1 ##[group]Run the slow tests", "09.1 ##[error]exit code 1"},
			[]string{"##[group]Run make test", "##[error]a warning", "##[group]Run the slow tests", "##[error]exit code 1"}},
		{"an error of a post step in the last second",
			[]string{"02.2 ##[group]Run make test", "09.1 ##[error]exit code 1", "09.2 Post job cleanup.", "09.3 ##[error]no cache"},
			[]string{"##[group]Run make test", "##[error]exit code 1"}},
		{"a group after the first second",
			[]string{"02.2 ##[group]Run make test", "03.0 one", "05.0 ##[group]Run the slow tests", "09.1 ##[error]exit code 1"},
			[]string{"##[group]Run make test", "one", "##[group]Run the slow tests", "##[error]exit code 1"}},
		{"an invalid byte",
			[]string{"02.2 ##[group]Run make test", "03.0 caf\xe9", "09.1 ##[error]exit code 1"},
			[]string{"##[group]Run make test", "caf", "##[error]exit code 1"}},
		{"an error of a later step after the last second",
			[]string{"02.2 ##[group]Run make test", "09.1 ##[error]exit code 1", "09.2 done", "10.0 ##[group]Run make report", "10.1 ##[error]no report"},
			[]string{"##[group]Run make test", "##[error]exit code 1"}},
		{"a group in the last second",
			[]string{"02.2 ##[group]Run make test", "09.0 ##[group]Run the last tests", "09.1 ##[error]exit code 1"},
			[]string{"##[group]Run make test", "##[group]Run the last tests", "##[error]exit code 1"}},
		{"a short step before in the first second",
			[]string{"02.0 ##[group]Run make lint", "02.1 linted", "02.2 ##[group]Run make test", "09.1 ##[error]exit code 1"},
			[]string{"##[group]Run make test", "##[error]exit code 1"}},
		{"a step without a first line, as the start of a container",
			[]string{"01.9 the end of the step before", "02.1 ##[command]docker pull", "09.1 ##[error]exit code 1"},
			[]string{"##[command]docker pull", "##[error]exit code 1"}},
		{"a first line in the second after the start",
			[]string{"02.9 the end of the step before", "03.0 ##[group]Run make test", "09.1 ##[error]exit code 1"},
			[]string{"##[group]Run make test", "##[error]exit code 1"}},
	} {
		var log strings.Builder
		for _, l := range tc.lines {
			second, text, _ := strings.Cut(l, " ")
			log.WriteString("2026-12-08T12:00:" + second + "000000Z " + text + "\n")
		}
		if got, err := stepOutput(strings.NewReader(log.String()), step, 1<<20, 65536); err != nil || got != strings.Join(tc.want, "\n") {
			t.Errorf("%s: %v\n%q, want\n%q", tc.name, err, got, tc.want)
		}
	}
}

// TestALongLogKeepsItsLastCharacters: the output is cut to the last characters, counted
// as characters, and none is broken.
func TestALongLogKeepsItsLastCharacters(t *testing.T) {
	long := strings.Repeat("2026-12-08T12:00:05.0000000Z "+strings.Repeat("aé漢🙂", 50)+"\n", 5000)
	f := &fakeLogHost{body: strings.Replace(jobLog, "2026-12-08T12:00:05.0", long+"2026-12-08T12:00:05.0", 1)}
	w, _ := logsOn(t, f, jobJSON, toLog)
	got, err := w.FailedLog(context.Background(), logToken, actionJob)
	if err != nil || utf8.RuneCountInString(got) != 65536 || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("%v, %d characters, valid %t", err, utf8.RuneCountInString(got), utf8.ValidString(got))
	}
	if !strings.HasSuffix(got, "🙂\nFAIL TestTotal\n  want 3, got 2\n##[error]Process completed with exit code 1.") {
		t.Errorf("the output ends with %q", got[len(got)-100:])
	}
}

// TestADownloadThatHangsEndsAtItsLimit: the time limit of the client covers the read of the
// body, and the error has no address.
func TestADownloadThatHangsEndsAtItsLimit(t *testing.T) {
	w, _ := logsOn(t, &fakeLogHost{}, jobJSON, toLog)
	// The handler blocks until the test ends, not until r.Context() is done: that is when
	// the client starts to close its connection, and it can still read the end of the body.
	ended := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
		rw.(http.Flusher).Flush()
		<-ended
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(ended) }) // Runs before srv.Close, which waits for the handler.
	transport := w.Client.HTTP.Transport.(*http.Transport)
	inner := transport.DialContext
	transport.TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "example.com"}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasSuffix(addr, ".windows.net:443") {
			addr = srv.Listener.Addr().String()
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		return inner(ctx, network, addr)
	}
	w.Client.HTTP.Timeout = 200 * time.Millisecond
	if _, err := w.FailedLog(context.Background(), logToken, actionJob); err == nil || !strings.Contains(err.Error(), "the download failed") || strings.Contains(err.Error(), "mustnotleak") {
		t.Errorf("%v", err)
	}
}

// TestALogIsReadUpToItsLimit: a log whose failed step ends after the limit is an error.
func TestALogIsReadUpToItsLimit(t *testing.T) {
	step := jobStep{StartedAt: time.Date(2026, 12, 8, 12, 0, 2, 0, time.UTC), CompletedAt: time.Date(2026, 12, 8, 12, 0, 9, 0, time.UTC)}
	if out, err := stepOutput(strings.NewReader(jobLog), step, 300, 65536); err == nil || out != "" {
		t.Errorf("%q, %v", out, err)
	}
}

// TestALogThatCannotBeReadIsAnErrorWithoutTheAddress: each failed read is an error with
// neither the signed address nor the token, and only a redirect over https to a host of
// logs is followed, once.
func TestALogThatCannotBeReadIsAnErrorWithoutTheAddress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		job      string
		check    FailedCheck
		redirect watchReply
		host     *fakeLogHost
		asked    int // the requests that the host of the logs gets
	}{
		{name: "a check of another App", check: FailedCheck{ID: 501, App: "example-checks"}, redirect: toLog},
		{name: "a job GitHub does not have", check: FailedCheck{ID: 502, App: "github-actions"}, redirect: toLog},
		{name: "a job with no step", job: `{"id":501,"steps":[]}`, redirect: toLog},
		{name: "a cancelled step", job: strings.ReplaceAll(jobJSON, `"failure"`, `"cancelled"`), redirect: toLog},
		{name: "404 for the log", redirect: watchReply{status: 404, body: `{"message":"Not Found"}`}},
		{name: "410 for the log", redirect: watchReply{status: 410, body: `{"message":"Gone"}`}},
		{name: "no address", redirect: watchReply{status: 302}},
		{name: "http", redirect: watchReply{status: 302, location: strings.Replace(signedLog, "https:", "http:", 1)}},
		{name: "another host", redirect: watchReply{status: 302, location: "https://logs.example.com/job.txt?" + logSignature}},
		{name: "a host that ends alike", redirect: watchReply{status: 302, location: "https://a.example.com/.blob.core.windows.net?" + logSignature}},
		{name: "a user", redirect: watchReply{status: 302, location: strings.Replace(signedLog, "https://", "https://a:b@", 1)}},
		{name: "another port", redirect: watchReply{status: 302, location: strings.Replace(signedLog, ".net/", ".net:8443/", 1)}},
		{name: "not an address", redirect: watchReply{status: 302, location: "https://results1.blob.core.windows.net/%zz?" + logSignature}},
		{name: "a second redirect", redirect: toLog, host: &fakeLogHost{status: 302, location: signedLog + "2"}, asked: 1},
		{name: "403 from the host of the logs", redirect: toLog, host: &fakeLogHost{status: 403, body: signedLog}, asked: 1},
		{name: "a log without the step", redirect: toLog, host: &fakeLogHost{body: "2026-12-08T12:00:00.1000000Z Current runner version\n"}, asked: 1},
	} {
		if tc.job == "" {
			tc.job = jobJSON
		}
		if tc.check.App == "" {
			tc.check = actionJob
		}
		if tc.host == nil {
			tc.host = &fakeLogHost{}
		}
		w, _ := logsOn(t, tc.host, tc.job, tc.redirect)
		got, err := w.FailedLog(context.Background(), logToken, tc.check)
		if err == nil || got != "" {
			t.Errorf("%s: %q, %v", tc.name, got, err)
			continue
		}
		if strings.Contains(err.Error(), "mustnotleak") || strings.Contains(err.Error(), fakeToken) {
			t.Errorf("%s: the error has a secret: %v", tc.name, err)
		}
		if len(tc.host.asked) != tc.asked {
			t.Errorf("%s: the host of the logs got %d requests, want %d", tc.name, len(tc.host.asked), tc.asked)
		}
	}
	w, _ := logsOn(t, &fakeLogHost{}, jobJSON, toLog)
	inner := w.Client.HTTP.Transport.(*http.Transport).DialContext
	w.Client.HTTP.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasSuffix(addr, ".windows.net:443") {
			return nil, errors.New("connection refused")
		}
		return inner(ctx, network, addr)
	}
	if _, err := w.FailedLog(context.Background(), logToken, actionJob); err == nil || strings.Contains(err.Error(), "mustnotleak") || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("a host that cannot be reached: %v", err)
	}
}

// TestALogTokenReadsActionsAlone: the mint asks for actions read on the repository by id
// and nothing else. A 422, and a token without the permission, are errors.
func TestALogTokenReadsActionsAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer watchReply
		ok     bool
	}{
		{"granted", mintAnswer(`{"actions":"read","metadata":"read"}`), true},
		{"no permission listed", mintAnswer(""), true},
		{"a token without it", mintAnswer(`{"metadata":"read"}`), false},
		{"a 422", watchReply{status: 422, body: notGranted}, false},
	} {
		m, f, _, _ := mintsOn(t, tc.answer)
		tok, err := m.Client.MintLogToken(context.Background(), m.AppID, m.Key, 42, 1001)
		if (err == nil) != tc.ok || (tok.Token != "") != tc.ok || (err != nil && strings.Contains(err.Error(), fakeToken)) {
			t.Errorf("%s: %v, %v", tc.name, tok, err)
		}
		if len(f.asked) != 1 || len(f.asked[0]) != 1 || f.asked[0]["actions"] != "read" || len(f.ids[0]) != 1 || f.ids[0][0] != 1001 {
			t.Errorf("%s: asked for %v on %v", tc.name, f.asked, f.ids)
		}
	}
}
