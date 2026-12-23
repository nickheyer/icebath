package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/pkg/clock"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// file writes data into a temporary directory file and returns its path.
func file(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// quoted formats path for shell invocation on the current OS.
func quoted(path string) string {
	if runtime.GOOS == "windows" {
		return `"` + path + `"`
	}
	return strs.Quote(path)
}

// helper writes a platform-specific test script and returns its shell invocation command line.
func helper(t *testing.T, unix, windows string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return quoted(file(t, "helper.cmd", []byte("@echo off\r\n"+strings.ReplaceAll(windows, "\n", "\r\n"))))
	}
	return strs.Quote(proc.Shell(), file(t, "helper.sh", []byte(unix)))
}

// printing builds a helper script that writes data to stdout and optionally records runs in counter.
func printing(t *testing.T, data []byte, counter string) string {
	t.Helper()
	out := quoted(file(t, "out", data))
	var unix, windows string
	if counter != "" {
		unix, windows = "printf x >> "+quoted(counter)+"\n", "echo x>>"+quoted(counter)+"\n"
	}
	return helper(t, unix+"cat "+out+"\n", windows+"type "+out+"\n")
}

// counter returns a path for recording script invocations.
func counter(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "runs")
}

// runs counts invocations recorded in counter.
func runs(t *testing.T, counter string) int {
	t.Helper()
	data, err := os.ReadFile(counter)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "x")
}

// minted runs Mint for provider dbx and fails the test on error.
func minted(t *testing.T, line string) (string, time.Duration) {
	t.Helper()
	token, ttl, err := Mint(context.Background(), line, "dbx", nil)
	if err != nil {
		t.Fatalf("Mint failed: %v", err)
	}
	return token, ttl
}

// failed asserts that err is an Error for dbx containing want.
func failed(t *testing.T, err error, want string) *Error {
	t.Helper()
	failure, ok := errors.AsType[*Error](err)
	if !ok {
		t.Fatalf("got %v, want *Error", err)
	}
	if failure.Provider != "dbx" || !strings.HasPrefix(failure.Error(), "Key command for dbx ") || !strings.HasSuffix(failure.Error(), ".") {
		t.Fatalf("error %q (provider=%q) missing expected prefix/sentence", failure.Error(), failure.Provider)
	}
	if !strings.Contains(failure.Error(), want) {
		t.Fatalf("error %q missing %q", failure.Error(), want)
	}
	return failure
}

// TestBareTokenIsTheWholeOutput verifies plain-text token trimming, BOM stripping, and zero TTL.
func TestBareTokenIsTheWholeOutput(t *testing.T) {
	t.Parallel()
	for printed, want := range map[string]string{
		"tok-abc":              "tok-abc",
		"tok-nl\n":             "tok-nl",
		"tok-crlf\r\n":         "tok-crlf",
		" \t tok-spaced \t\n":  "tok-spaced",
		mark + "tok-bom\n":     "tok-bom",
		"tok\x1f":              "tok",
		"{not json":            "{not json",
		`{"a":"1"} {"b":"2"}`:  `{"a":"1"} {"b":"2"}`,
		`  ["access_token"]  `: `["access_token"]`,
	} {
		token, ttl := minted(t, printing(t, []byte(printed), ""))
		if token != want || ttl != 0 {
			t.Errorf("%q -> (%q, %v), want (%q, 0)", printed, token, ttl, want)
		}
	}
}

// TestJSONGivesTheAccessTokenAndItsLifetime verifies JSON access_token, expires_in, and Python json numeric constants.
func TestJSONGivesTheAccessTokenAndItsLifetime(t *testing.T) {
	t.Parallel()
	hour := time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05.000000-07:00")
	for _, c := range []struct {
		printed string
		token   string
		ttl     time.Duration
	}{
		{`{"access_token":"tok-json","expires_in":3600}`, "tok-json", time.Hour},
		{"\n  {\"access_token\": \" tok-trim \", \"expires_in\": 0.5}\n", "tok-trim", 500 * time.Millisecond},
		{`{"access_token":"t","expires_in":120,"expiry":"` + hour + `"}`, "t", 2 * time.Minute},
		{`{"access_token":"t","expires_in":1e-12}`, "t", 1},
		{`{"access_token":"t","expires_in":1e400}`, "t", math.MaxInt64},
		{`{"access_token":"t","expires_in":0}`, "t", 0},
		{`{"access_token":"t","expires_in":-5}`, "t", 0},
		{`{"access_token":"t","expires_in":"3600"}`, "t", 0},
		{`{"access_token":"t","expires_in":true}`, "t", 0},
		{`{"access_token":12345,"expires_in":60}`, "12345", time.Minute},
		{`{"access_token":true}`, "True", 0},
		{`{"access_token":1.5}`, "1.5", 0},
		{`{"access_token":"t","expires_in":Infinity}`, "t", math.MaxInt64},
		{`{"access_token":"t","expires_in":-Infinity}`, "t", 0},
		{`{"access_token":"t","expires_in":NaN,"expiry":NaN}`, "t", 0},
		{`{"access_token":NaN}`, "nan", 0},
		{`{"access_token":-Infinity}`, "-inf", 0},
		{`{"access_token":"NaN \"Infinity\\","note":"-Infinity"}`, `NaN "Infinity\`, 0},
	} {
		token, ttl := minted(t, printing(t, []byte(c.printed), ""))
		if token != c.token || ttl != c.ttl {
			t.Errorf("%s -> (%q, %v), want (%q, %v)", c.printed, token, ttl, c.token, c.ttl)
		}
	}
}

// TestISOExpiryGivesTheTimeLeft verifies expiry and expiresOn timestamp parsing and fallback precedence.
func TestISOExpiryGivesTheTimeLeft(t *testing.T) {
	t.Parallel()
	iso := func(from time.Duration) string {
		return time.Now().UTC().Add(from).Format("2006-01-02T15:04:05.000000-07:00")
	}
	naive := time.Now().UTC().Add(30 * time.Minute).Format("2006-01-02 15:04:05.000000")
	for _, c := range []struct {
		printed   string
		low, high time.Duration
	}{
		{`{"access_token":"t","expiry":"` + iso(time.Hour) + `"}`, 3500 * time.Second, time.Hour},
		{`{"access_token":"t","expiresOn":"` + naive + `"}`, 1700 * time.Second, 30 * time.Minute},
		{`{"access_token":"t","expiry":"` + iso(-time.Minute) + `","expiresOn":"` + naive + `"}`, 1700 * time.Second, 30 * time.Minute},
		{`{"access_token":"t","expiry":"` + iso(time.Hour) + `","expiresOn":"` + naive + `"}`, 3500 * time.Second, time.Hour},
		{`{"access_token":"t","expiry":"whenever"}`, 0, 0},
		{`{"access_token":"t","expiry":"` + iso(-time.Minute) + `"}`, 0, 0},
		{`{"access_token":"t","expiry":1893456000}`, 0, 0},
		{`{"access_token":"t","expiry":null}`, 0, 0},
	} {
		token, ttl := minted(t, printing(t, []byte(c.printed), ""))
		if token != "t" || ttl < c.low || ttl > c.high || (c.high > 0 && ttl == c.low) {
			t.Errorf("%s -> (%q, %v), want (\"t\", [%v, %v])", c.printed, token, ttl, c.low, c.high)
		}
	}
}

// TestMoreThanOneLineIsRefused verifies that multi-line plain output and multi-line JSON tokens are rejected.
func TestMoreThanOneLineIsRefused(t *testing.T) {
	t.Parallel()
	for _, printed := range []string{"banner\ntok-real", "banner\r\ntok-real\r\n", "banner\rtok-real"} {
		_, _, err := Mint(context.Background(), printing(t, []byte(printed), ""), "dbx", nil)
		failed(t, err, "returned multi-line output.")
	}
	_, _, err := Mint(context.Background(), printing(t, []byte(`{"access_token":"tok\nreal"}`), ""), "dbx", nil)
	failed(t, err, "multi-line access_token field.")
}

// TestJSONWithoutATokenIsRefused verifies that missing, falsy, array, or object access_token values are rejected.
func TestJSONWithoutATokenIsRefused(t *testing.T) {
	t.Parallel()
	for _, printed := range []string{`{"nope":1}`, `{"access_token":""}`, `{"access_token":"   "}`, `{"access_token":null}`,
		`{"access_token":false}`, `{"access_token":0}`, `{"access_token":0.0}`, `{"access_token":["x"]}`, `{"access_token":{"a":1}}`} {
		_, _, err := Mint(context.Background(), printing(t, []byte(printed), ""), "dbx", nil)
		failed(t, err, "without a token in access_token.")
	}
}

// TestNothingPrintedIsRefused verifies that empty or whitespace-only output is rejected.
func TestNothingPrintedIsRefused(t *testing.T) {
	t.Parallel()
	for _, printed := range []string{"", " \n\t\r\n"} {
		_, _, err := Mint(context.Background(), printing(t, []byte(printed), ""), "dbx", nil)
		failed(t, err, "produced empty output.")
	}
}

// TestFailureNamesTheStatusAndNeverTheCommandOrItsOutput ensures errors report exit status without leaking command lines or output.
func TestFailureNamesTheStatusAndNeverTheCommandOrItsOutput(t *testing.T) {
	t.Parallel()
	line := helper(t, "printf 'SENTINEL-OUT'\nprintf 'SENTINEL-ERR' >&2\nexit 3\n",
		"echo SENTINEL-OUT\necho SENTINEL-ERR 1>&2\nexit /b 3\n") + " --client-secret=SENTINEL-SECRET"
	_, _, err := Mint(context.Background(), line, "dbx", nil)
	failure := failed(t, err, "exited with status 3.")
	if strings.Contains(failure.Error(), "SENTINEL") {
		t.Fatalf("error %q leaked command or output", failure.Error())
	}
}

// TestUndecodableOutputIsReplaced verifies invalid UTF-8 bytes become replacement runes without failing Mint.
func TestUndecodableOutputIsReplaced(t *testing.T) {
	t.Parallel()
	token, ttl := minted(t, printing(t, []byte("tok\xff"), ""))
	if token != "tok"+string(unicode.ReplacementChar) || ttl != 0 {
		t.Fatalf("got (%q, %v)", token, ttl)
	}
}

// TestTooMuchOutputIsRefused verifies stdout exceeding 1 MiB is rejected.
func TestTooMuchOutputIsRefused(t *testing.T) {
	t.Parallel()
	_, _, err := Mint(context.Background(), printing(t, bytes.Repeat([]byte("a"), most+1), ""), "dbx", nil)
	failed(t, err, "output exceeded 1 MiB.")
}

// TestBlankCommandRunsNothing verifies blank command lines fail without spawning a shell.
func TestBlankCommandRunsNothing(t *testing.T) {
	t.Parallel()
	_, _, err := Mint(context.Background(), " \t\n", "dbx", nil)
	failed(t, err, "is blank")
	_, err = New("   ", "dbx", nil, nil).Token(context.Background())
	failed(t, err, "is blank")
}

// TestCommandRunsInTheEnvironmentGiven verifies isolated command env vs process env and dynamic env re-reads on Forget.
func TestCommandRunsInTheEnvironmentGiven(t *testing.T) {
	t.Setenv("ICEBATH_KEY_TEST_OUTER", "-outer")
	line := helper(t, "printf '%s%s' \"$ICEBATH_KEY_TEST_TOKEN\" \"$ICEBATH_KEY_TEST_OUTER\"\n",
		"echo %ICEBATH_KEY_TEST_TOKEN%%ICEBATH_KEY_TEST_OUTER%\n")
	env := proc.Machine()
	env["ICEBATH_KEY_TEST_TOKEN"] = "tok-env"
	if token, _, err := Mint(context.Background(), line, "dbx", env); err != nil || token != "tok-env" {
		t.Fatalf("Mint with explicit env = (%q, %v)", token, err)
	}
	if token, _ := minted(t, line); token != "-outer" {
		t.Fatalf("Mint with process env = %q, want -outer", token)
	}
	value := "tok-one"
	s := New(line, "dbx", func() map[string]string {
		env := proc.Machine()
		env["ICEBATH_KEY_TEST_TOKEN"] = value
		return env
	}, nil)
	if token, err := s.Token(context.Background()); err != nil || token != "tok-one" {
		t.Fatalf("first Token = (%q, %v)", token, err)
	}
	value = "tok-two"
	if token, err := s.Token(context.Background()); err != nil || token != "tok-one" {
		t.Fatalf("cached Token = (%q, %v)", token, err)
	}
	s.Forget()
	if token, err := s.Token(context.Background()); err != nil || token != "tok-two" {
		t.Fatalf("refreshed Token = (%q, %v)", token, err)
	}
}

// TestSlowHelperIsStopped verifies hanging helpers and background children are terminated after the mint limit, which the error names.
func TestSlowHelperIsStopped(t *testing.T) {
	t.Parallel()
	line := helper(t, "sleep 120 &\nsleep 120\n", "start /b \"\" ping -n 121 127.0.0.1\nping -n 121 127.0.0.1 >nul\n")
	limit := 300 * time.Millisecond
	began := time.Now()
	_, _, err := mint(context.Background(), line, "dbx", nil, limit, drain)
	failed(t, err, "timed out after 300 milliseconds and was stopped.")
	if took := time.Since(began); took < limit || took > time.Minute {
		t.Fatalf("Mint returned after %v", took)
	}
	ended, cancel := context.WithDeadline(context.Background(), time.Time{})
	defer cancel()
	failed(t, failure(context.Background(), ended, nil, "dbx", mintLimit, context.DeadlineExceeded),
		"timed out after 15 seconds and was stopped.")
}

// TestLeftoverProcessDoesNotHoldTheMint verifies Mint returns promptly once the helper exits even if a background child keeps stdout open.
func TestLeftoverProcessDoesNotHoldTheMint(t *testing.T) {
	t.Parallel()
	line := helper(t, "sleep 20 &\nprintf tok\n", "start /b \"\" ping -n 21 127.0.0.1 >nul\necho tok\n")
	began := time.Now()
	token, _, err := mint(context.Background(), line, "dbx", nil, mintLimit, 50*time.Millisecond)
	if err != nil || token != "tok" {
		t.Fatalf("got (%q, %v), want tok", token, err)
	}
	if took := time.Since(began); took >= mintLimit {
		t.Fatalf("Mint returned after %v", took)
	}
}

// TestCallerEndStopsTheHelper verifies caller context cancellation stops the helper immediately.
func TestCallerEndStopsTheHelper(t *testing.T) {
	t.Parallel()
	line := helper(t, "sleep 120 &\nsleep 120\n", "start /b \"\" ping -n 121 127.0.0.1\nping -n 121 127.0.0.1 >nul\n")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, _, err := Mint(ctx, line, "dbx", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got err=%v, want DeadlineExceeded", err)
	}
	if took := time.Since(began); took >= mintLimit {
		t.Fatalf("Mint returned after %v", took)
	}
}

// TestTokenIsKeptForItsLifetime verifies cache TTLs (15m default, TTL-1m leeway, 5s floor) and re-mint after expiry.
func TestTokenIsKeptForItsLifetime(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		printed   string
		low, high time.Duration
	}{
		{"tok", unstated - time.Minute, unstated},
		{`{"access_token":"tok","expires_in":3600}`, time.Hour - leeway - time.Minute, time.Hour - leeway},
		{`{"access_token":"tok","expires_in":1}`, 0, floor},
	} {
		count := counter(t)
		s := New(printing(t, []byte(c.printed), count), "dbx", nil, nil)
		for range 2 {
			if token, err := s.Token(context.Background()); err != nil || token != "tok" {
				t.Fatalf("%s -> (%q, %v)", c.printed, token, err)
			}
		}
		if n := runs(t, count); n != 1 {
			t.Fatalf("%s ran %d times, want 1", c.printed, n)
		}
		s.mu.Lock()
		left := s.expires - clock.Deadline()
		s.expires = 0
		s.mu.Unlock()
		if left <= c.low || left > c.high {
			t.Fatalf("%s TTL remaining = %v, want (%v, %v]", c.printed, left, c.low, c.high)
		}
		if token, err := s.Token(context.Background()); err != nil || token != "tok" {
			t.Fatalf("%s after expiry -> (%q, %v)", c.printed, token, err)
		}
		if n := runs(t, count); n != 2 {
			t.Fatalf("%s ran %d times after expiry, want 2", c.printed, n)
		}
	}
}

// TestISODeadlineSpendsTheKeptToken verifies that cached tokens with an ISO expiry re-mint once expired.
func TestISODeadlineSpendsTheKeptToken(t *testing.T) {
	t.Parallel()
	count := counter(t)
	deadline := time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05.000000-07:00")
	s := New(printing(t, []byte(`{"access_token":"t","expiry":"`+deadline+`"}`), count), "dbx", nil, nil)
	if _, err := s.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	left := s.expires - clock.Deadline()
	s.expires = clock.Deadline() - time.Second
	s.mu.Unlock()
	if left <= time.Hour-leeway-time.Minute || left > time.Hour-leeway {
		t.Fatalf("TTL remaining = %v", left)
	}
	if _, err := s.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := runs(t, count); n != 2 {
		t.Fatalf("ran %d times, want 2", n)
	}
}

// TestTokenThatExpiredWhileMintingIsNotKept verifies tokens expiring during execution are rejected and not cached.
func TestTokenThatExpiredWhileMintingIsNotKept(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "slept")
	out := quoted(file(t, "out", []byte(`{"access_token":"t","expires_in":1}`)))
	line := helper(t, "if [ ! -e "+quoted(marker)+" ]; then : > "+quoted(marker)+"; sleep 0.5; fi\ncat "+out+"\n",
		"if not exist "+quoted(marker)+" (\n  type nul > "+quoted(marker)+"\n  ping -n 2 127.0.0.1 >nul\n)\ntype "+out+"\n")
	s := New(line, "dbx", nil, nil)
	if s.least != floor {
		t.Fatalf("New keeps tokens at least %v, want %v", s.least, floor)
	}
	s.least = 100 * time.Millisecond
	_, err := s.Token(context.Background())
	failed(t, err, "returned a token that expired before finishing.")
	s.mu.Lock()
	kept := s.token
	s.mu.Unlock()
	if kept != "" {
		t.Fatalf("unexpected cached token %q", kept)
	}
	s.least = floor
	if token, err := s.Token(context.Background()); err != nil || token != "t" {
		t.Fatalf("subsequent Token = (%q, %v)", token, err)
	}
}

// TestForgetMintsAgain verifies Forget forces the next Token call to re-run the command.
func TestForgetMintsAgain(t *testing.T) {
	t.Parallel()
	count := counter(t)
	s := New(printing(t, []byte("tok"), count), "dbx", nil, nil)
	for range 2 {
		if token, err := s.Token(context.Background()); err != nil || token != "tok" {
			t.Fatalf("Token = (%q, %v)", token, err)
		}
		s.Forget()
	}
	if n := runs(t, count); n != 2 {
		t.Fatalf("ran %d times, want 2", n)
	}
}

// TestOneMintServesTwoCallers verifies concurrent callers share a single mint execution.
func TestOneMintServesTwoCallers(t *testing.T) {
	t.Parallel()
	count := counter(t)
	s := New(printing(t, []byte("tok-shared"), count), "dbx", nil, nil)
	tokens, errs := make([]string, 2), make([]error, 2)
	var wg sync.WaitGroup
	s.slot <- struct{}{}
	for i := range 2 {
		wg.Go(func() { tokens[i], errs[i] = s.Token(context.Background()) })
	}
	<-s.slot
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil || tokens[i] != "tok-shared" {
			t.Fatalf("caller %d got (%q, %v)", i, tokens[i], errs[i])
		}
	}
	if n := runs(t, count); n != 1 {
		t.Fatalf("ran %d times for two callers, want 1", n)
	}
}

// TestWaiterLeavesWithItsContext verifies a caller waiting on the mint slot aborts on context cancellation without running the command.
func TestWaiterLeavesWithItsContext(t *testing.T) {
	t.Parallel()
	count := counter(t)
	s := New(printing(t, []byte("tok"), count), "dbx", nil, nil)
	s.slot <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Token(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got err=%v, want context.Canceled", err)
	}
	<-s.slot
	if n := runs(t, count); n != 0 {
		t.Fatalf("ran %d times, want 0", n)
	}
}

// TestRefusedCommandIsNeverStarted verifies the refuse callback blocks new mints while still serving valid cached tokens.
func TestRefusedCommandIsNeverStarted(t *testing.T) {
	t.Parallel()
	count := counter(t)
	reason := "The profile work runs elsewhere"
	s := New(printing(t, []byte("tok"), count), "dbx", nil, func() string { return reason })
	_, err := s.Token(context.Background())
	failed(t, err, "was not run. The profile work runs elsewhere.")
	if n := runs(t, count); n != 0 {
		t.Fatalf("refused command ran %d times", n)
	}
	reason = ""
	if token, err := s.Token(context.Background()); err != nil || token != "tok" {
		t.Fatalf("Token = (%q, %v)", token, err)
	}
	reason = "The profile work runs elsewhere."
	if token, err := s.Token(context.Background()); err != nil || token != "tok" {
		t.Fatalf("cached Token = (%q, %v)", token, err)
	}
	if n := runs(t, count); n != 1 {
		t.Fatalf("ran %d times, want 1", n)
	}
}

// TestIdentityIsTheCommandLine verifies Identity returns the trimmed command line with a cmd: prefix.
func TestIdentityIsTheCommandLine(t *testing.T) {
	t.Parallel()
	if got := New("  print-token --profile work \n", "dbx", nil, nil).Identity(); got != "cmd:print-token --profile work" {
		t.Fatalf("Identity = %q", got)
	}
}

// TestTextIsWhatPythonWrites verifies JSON value stringification matches Python str() formatting.
func TestTextIsWhatPythonWrites(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		"12345": "12345", "-7": "-7", "0": "", "-0": "", "123456789012345678901234567890": "123456789012345678901234567890",
		"1.5": "1.5", "0.1": "0.1", "1E5": "100000.0", "1e15": "1000000000000000.0", "1e16": "1e+16", "1.5e300": "1.5e+300",
		"0.0001": "0.0001", "0.00001": "1e-05", "-2.5e-7": "-2.5e-07", "0.0": "", "-0.0": "", "1e-400": "", "1e400": "inf",
		"-1e400": "-inf",
	} {
		if got := text(json.Number(value)); got != want {
			t.Errorf("text(%s) = %q, want %q", value, got, want)
		}
	}
	for _, c := range []struct {
		value any
		want  string
	}{{"tok", "tok"}, {true, "True"}, {false, ""}, {nil, ""}, {[]any{"tok"}, ""}, {map[string]any{"a": "tok"}, ""}} {
		if got := text(c.value); got != c.want {
			t.Errorf("text(%v) = %q, want %q", c.value, got, c.want)
		}
	}
}
