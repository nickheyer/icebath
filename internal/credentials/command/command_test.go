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

	"github.com/nickheyer/icebath/v2/pkg/clock"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Path of a file the test writes with the bytes given, in a folder of its own
func file(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A path as a helper script of this system names it
func quoted(path string) string {
	if runtime.GOOS == "windows" {
		return `"` + path + `"`
	}
	return strs.Quote(path)
}

// Command line of a helper script the test writes to a temp folder for the system it runs on: the POSIX shell lines on unix, the batch
// lines on Windows. The shell reads the script rather than running it, so no other test starting a process meanwhile can hold it busy
func helper(t *testing.T, unix, windows string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return quoted(file(t, "helper.cmd", []byte("@echo off\r\n"+strings.ReplaceAll(windows, "\n", "\r\n"))))
	}
	return strs.Quote(proc.Shell(), file(t, "helper.sh", []byte(unix)))
}

// Command line of a helper that prints the bytes given and nothing else, a mark added to the counter file each time it runs when one is
// named
func printing(t *testing.T, data []byte, counter string) string {
	t.Helper()
	out := quoted(file(t, "out", data))
	var unix, windows string
	if counter != "" {
		unix, windows = "printf x >> "+quoted(counter)+"\n", "echo x>>"+quoted(counter)+"\n"
	}
	return helper(t, unix+"cat "+out+"\n", windows+"type "+out+"\n")
}

// Path of a counter file a helper marks each time it runs, not there yet
func counter(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "runs")
}

// Times a helper ran, by the marks in its counter file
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

// The token and lifetime of one mint of the line for the provider dbx, failing the test on an error
func minted(t *testing.T, line string) (string, time.Duration) {
	t.Helper()
	token, ttl, err := Mint(context.Background(), line, "dbx", nil)
	if err != nil {
		t.Fatalf("the mint failed: %v", err)
	}
	return token, ttl
}

// The Error a call for the provider dbx ended with, checked to name dbx, to be a sentence and to say what is wanted
func failed(t *testing.T, err error, want string) *Error {
	t.Helper()
	failure, ok := errors.AsType[*Error](err)
	if !ok {
		t.Fatalf("the call ended with %v, not an Error", err)
	}
	if failure.Provider != "dbx" || !strings.HasPrefix(failure.Error(), "The key command of dbx ") || !strings.HasSuffix(failure.Error(), ".") {
		t.Fatalf("the error %q of %q does not name the provider in a sentence", failure.Error(), failure.Provider)
	}
	if !strings.Contains(failure.Error(), want) {
		t.Fatalf("the error %q does not say %q", failure.Error(), want)
	}
	return failure
}

// TestBareTokenIsTheWholeOutput checks a command that prints the token alone: the white space around it, a trailing newline of either
// system and a byte order mark are dropped, and no lifetime is stated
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
			t.Errorf("%q gave %q for %v, want %q with no lifetime", printed, token, ttl, want)
		}
	}
}

// TestJSONGivesTheAccessTokenAndItsLifetime checks the OAuth token response shape: access_token is the token, and expires_in is its
// lifetime when it is a number above zero, winning over an ISO expiry beside it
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
			t.Errorf("%s gave %q for %v, want %q for %v", c.printed, token, ttl, c.token, c.ttl)
		}
	}
}

// TestISOExpiryGivesTheTimeLeft checks the deadline helpers print in place of a lifetime: expiry, then the Azure CLI's expiresOn, the
// first that is a time still to come, a time with no zone read as UTC. Junk, a time gone by and a number give no lifetime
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
			t.Errorf("%s gave %q for %v, want t for a lifetime from %v to %v", c.printed, token, ttl, c.low, c.high)
		}
	}
}

// TestMoreThanOneLineIsRefused checks that a token is never one line picked from several, as a banner or a warning sent as the key fails
// later and further from its cause, and that a JSON token holding a line break is refused too
func TestMoreThanOneLineIsRefused(t *testing.T) {
	t.Parallel()
	for _, printed := range []string{"banner\ntok-real", "banner\r\ntok-real\r\n", "banner\rtok-real"} {
		_, _, err := Mint(context.Background(), printing(t, []byte(printed), ""), "dbx", nil)
		failed(t, err, "printed more than one line.")
	}
	_, _, err := Mint(context.Background(), printing(t, []byte(`{"access_token":"tok\nreal"}`), ""), "dbx", nil)
	failed(t, err, "access_token field holds more than one line.")
}

// TestJSONWithoutATokenIsRefused checks a JSON object whose access_token is missing or holds what Python counts as false, or an array or
// an object, which hold no token
func TestJSONWithoutATokenIsRefused(t *testing.T) {
	t.Parallel()
	for _, printed := range []string{`{"nope":1}`, `{"access_token":""}`, `{"access_token":"   "}`, `{"access_token":null}`,
		`{"access_token":false}`, `{"access_token":0}`, `{"access_token":0.0}`, `{"access_token":["x"]}`, `{"access_token":{"a":1}}`} {
		_, _, err := Mint(context.Background(), printing(t, []byte(printed), ""), "dbx", nil)
		failed(t, err, "no token in its access_token field.")
	}
}

// TestNothingPrintedIsRefused checks a command that prints nothing or only white space
func TestNothingPrintedIsRefused(t *testing.T) {
	t.Parallel()
	for _, printed := range []string{"", " \n\t\r\n"} {
		_, _, err := Mint(context.Background(), printing(t, []byte(printed), ""), "dbx", nil)
		failed(t, err, "printed nothing.")
	}
}

// TestFailureNamesTheStatusAndNeverTheCommandOrItsOutput checks a command that exits with a failure: the error says the status and names
// the provider, and leaves out the command line and what the command printed to either stream, any of which may hold a secret
func TestFailureNamesTheStatusAndNeverTheCommandOrItsOutput(t *testing.T) {
	t.Parallel()
	line := helper(t, "printf 'SENTINEL-OUT'\nprintf 'SENTINEL-ERR' >&2\nexit 3\n",
		"echo SENTINEL-OUT\necho SENTINEL-ERR 1>&2\nexit /b 3\n") + " --client-secret=SENTINEL-SECRET"
	_, _, err := Mint(context.Background(), line, "dbx", nil)
	failure := failed(t, err, "exited with status 3.")
	if strings.Contains(failure.Error(), "SENTINEL") {
		t.Fatalf("the error %q shows the command or what it printed", failure.Error())
	}
}

// TestUndecodableOutputIsReplaced checks that a byte that is not UTF-8 becomes the replacement character rather than failing the mint
func TestUndecodableOutputIsReplaced(t *testing.T) {
	t.Parallel()
	token, ttl := minted(t, printing(t, []byte("tok\xff"), ""))
	if token != "tok"+string(unicode.ReplacementChar) || ttl != 0 {
		t.Fatalf("the mint gave %q for %v", token, ttl)
	}
}

// TestTooMuchOutputIsRefused checks a command that prints more than any key needs
func TestTooMuchOutputIsRefused(t *testing.T) {
	t.Parallel()
	_, _, err := Mint(context.Background(), printing(t, bytes.Repeat([]byte("a"), most+1), ""), "dbx", nil)
	failed(t, err, "printed more than 1 MiB")
}

// TestBlankCommandRunsNothing checks that a blank command line gives no key and no shell is started for it
func TestBlankCommandRunsNothing(t *testing.T) {
	t.Parallel()
	_, _, err := Mint(context.Background(), " \t\n", "dbx", nil)
	failed(t, err, "is blank")
	_, err = New("   ", "dbx", nil, nil).Token(context.Background())
	failed(t, err, "is blank")
}

// TestCommandRunsInTheEnvironmentGiven checks that the environment given is the whole environment of the command, this process's own
// variables left out, that a command of no environment runs in this process's own, and that a source reads its environment at each mint
func TestCommandRunsInTheEnvironmentGiven(t *testing.T) {
	t.Setenv("ICEBATH_KEY_TEST_OUTER", "-outer")
	line := helper(t, "printf '%s%s' \"$ICEBATH_KEY_TEST_TOKEN\" \"$ICEBATH_KEY_TEST_OUTER\"\n",
		"echo %ICEBATH_KEY_TEST_TOKEN%%ICEBATH_KEY_TEST_OUTER%\n")
	env := proc.Machine()
	env["ICEBATH_KEY_TEST_TOKEN"] = "tok-env"
	if token, _, err := Mint(context.Background(), line, "dbx", env); err != nil || token != "tok-env" {
		t.Fatalf("the mint in the environment given gave %q, %v", token, err)
	}
	if token, _ := minted(t, line); token != "-outer" {
		t.Fatalf("the mint in this process's environment gave %q", token)
	}
	value := "tok-one"
	s := New(line, "dbx", func() map[string]string {
		env := proc.Machine()
		env["ICEBATH_KEY_TEST_TOKEN"] = value
		return env
	}, nil)
	if token, err := s.Token(context.Background()); err != nil || token != "tok-one" {
		t.Fatalf("the source gave %q, %v", token, err)
	}
	value = "tok-two"
	if token, err := s.Token(context.Background()); err != nil || token != "tok-one" {
		t.Fatalf("the kept token gave %q, %v", token, err)
	}
	s.Forget()
	if token, err := s.Token(context.Background()); err != nil || token != "tok-two" {
		t.Fatalf("the next mint gave %q, %v", token, err)
	}
}

// TestSlowHelperIsStopped checks the 15 second bound: a helper that hangs, with a process it started still holding its output open, is
// stopped with that process, and the mint says so without waiting for either
func TestSlowHelperIsStopped(t *testing.T) {
	t.Parallel()
	line := helper(t, "sleep 120 &\nsleep 120\n", "start /b \"\" ping -n 121 127.0.0.1\nping -n 121 127.0.0.1 >nul\n")
	began := time.Now()
	_, _, err := Mint(context.Background(), line, "dbx", nil)
	failed(t, err, "took longer than 15 seconds, so it was stopped.")
	if took := time.Since(began); took < mintLimit || took > time.Minute {
		t.Fatalf("the mint returned after %v", took)
	}
}

// TestLeftoverProcessDoesNotHoldTheMint checks a helper that prints its token and ends while a process it started still holds its output
// open: the token is read once the helper ended, without waiting for that process
func TestLeftoverProcessDoesNotHoldTheMint(t *testing.T) {
	t.Parallel()
	line := helper(t, "sleep 20 &\nprintf tok\n", "start /b \"\" ping -n 21 127.0.0.1 >nul\necho tok\n")
	began := time.Now()
	if token, _ := minted(t, line); token != "tok" {
		t.Fatalf("the mint gave %q", token)
	}
	if took := time.Since(began); took >= mintLimit {
		t.Fatalf("the mint returned after %v", took)
	}
}

// TestCallerEndStopsTheHelper checks that a mint whose caller leaves stops the helper at once and returns the caller's own reason
func TestCallerEndStopsTheHelper(t *testing.T) {
	t.Parallel()
	line := helper(t, "sleep 120 &\nsleep 120\n", "start /b \"\" ping -n 121 127.0.0.1\nping -n 121 127.0.0.1 >nul\n")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, _, err := Mint(ctx, line, "dbx", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the mint ended with %v", err)
	}
	if took := time.Since(began); took >= mintLimit {
		t.Fatalf("the mint returned after %v", took)
	}
}

// TestTokenIsKeptForItsLifetime checks the cache: a token is kept between calls, a minute short of its lifetime, 15 minutes when none
// is stated, and 5 seconds when it lives less than the minute. Once that time passes the command runs again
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
				t.Fatalf("%s gave %q, %v", c.printed, token, err)
			}
		}
		if n := runs(t, count); n != 1 {
			t.Fatalf("%s ran %d times for two calls", c.printed, n)
		}
		s.mu.Lock()
		left := s.expires - clock.Deadline()
		s.expires = 0
		s.mu.Unlock()
		if left <= c.low || left > c.high {
			t.Fatalf("%s is kept %v more, want more than %v and at most %v", c.printed, left, c.low, c.high)
		}
		if token, err := s.Token(context.Background()); err != nil || token != "tok" {
			t.Fatalf("%s gave %q, %v once spent", c.printed, token, err)
		}
		if n := runs(t, count); n != 2 {
			t.Fatalf("%s ran %d times once spent", c.printed, n)
		}
	}
}

// TestISODeadlineSpendsTheKeptToken checks that a token whose command stated its deadline as a time is minted again once the deadline
// passes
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
		t.Fatalf("the token is kept %v more", left)
	}
	if _, err := s.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := runs(t, count); n != 2 {
		t.Fatalf("the command ran %d times", n)
	}
}

// TestTokenThatExpiredWhileMintingIsNotKept checks a token whose lifetime ran out while its command ran, as in a suspend: the call is
// refused, nothing is kept, and the next call mints again
func TestTokenThatExpiredWhileMintingIsNotKept(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "slept")
	out := quoted(file(t, "out", []byte(`{"access_token":"t","expires_in":1}`)))
	line := helper(t, "if [ ! -e "+quoted(marker)+" ]; then : > "+quoted(marker)+"; sleep 7; fi\ncat "+out+"\n",
		"if not exist "+quoted(marker)+" (\n  type nul > "+quoted(marker)+"\n  ping -n 8 127.0.0.1 >nul\n)\ntype "+out+"\n")
	s := New(line, "dbx", nil, nil)
	_, err := s.Token(context.Background())
	failed(t, err, "printed a token that had expired by the time it finished.")
	s.mu.Lock()
	kept := s.token
	s.mu.Unlock()
	if kept != "" {
		t.Fatalf("the source keeps %q", kept)
	}
	if token, err := s.Token(context.Background()); err != nil || token != "t" {
		t.Fatalf("the next call gave %q, %v", token, err)
	}
}

// TestForgetMintsAgain checks that a dropped token is never handed out again: the next call runs the command
func TestForgetMintsAgain(t *testing.T) {
	t.Parallel()
	count := counter(t)
	s := New(printing(t, []byte("tok"), count), "dbx", nil, nil)
	for range 2 {
		if token, err := s.Token(context.Background()); err != nil || token != "tok" {
			t.Fatalf("the source gave %q, %v", token, err)
		}
		s.Forget()
	}
	if n := runs(t, count); n != 2 {
		t.Fatalf("the command ran %d times", n)
	}
}

// TestOneMintServesTwoCallers checks that two callers at once run the command once and get the one token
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
			t.Fatalf("caller %d got %q, %v", i, tokens[i], errs[i])
		}
	}
	if n := runs(t, count); n != 1 {
		t.Fatalf("the command ran %d times for two callers", n)
	}
}

// TestWaiterLeavesWithItsContext checks that a caller waiting for another's mint leaves when its context ends, starting nothing
func TestWaiterLeavesWithItsContext(t *testing.T) {
	t.Parallel()
	count := counter(t)
	s := New(printing(t, []byte("tok"), count), "dbx", nil, nil)
	s.slot <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Token(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("the waiter left with %v", err)
	}
	<-s.slot
	if n := runs(t, count); n != 0 {
		t.Fatalf("the command ran %d times", n)
	}
}

// TestRefusedCommandIsNeverStarted checks the refusal asked before each mint, as for a profile a plugin runs elsewhere: its reason ends
// the call and the command never starts; once nothing refuses, the same source mints, and a kept token is still handed out
func TestRefusedCommandIsNeverStarted(t *testing.T) {
	t.Parallel()
	count := counter(t)
	reason := "The profile work runs elsewhere"
	s := New(printing(t, []byte("tok"), count), "dbx", nil, func() string { return reason })
	_, err := s.Token(context.Background())
	failed(t, err, "was not run. The profile work runs elsewhere.")
	if n := runs(t, count); n != 0 {
		t.Fatalf("the refused command ran %d times", n)
	}
	reason = ""
	if token, err := s.Token(context.Background()); err != nil || token != "tok" {
		t.Fatalf("the source gave %q, %v", token, err)
	}
	reason = "The profile work runs elsewhere."
	if token, err := s.Token(context.Background()); err != nil || token != "tok" {
		t.Fatalf("the kept token gave %q, %v", token, err)
	}
	if n := runs(t, count); n != 1 {
		t.Fatalf("the command ran %d times", n)
	}
}

// TestIdentityIsTheCommandLine checks that a source keeps one identity for caches, its command line without the space around it
func TestIdentityIsTheCommandLine(t *testing.T) {
	t.Parallel()
	if got := New("  print-token --profile work \n", "dbx", nil, nil).Identity(); got != "cmd:print-token --profile work" {
		t.Fatalf("the identity is %q", got)
	}
}

// TestTextIsWhatPythonWrites checks the JSON values a token is read from as Python's str() writes them, and those that hold none
func TestTextIsWhatPythonWrites(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		"12345": "12345", "-7": "-7", "0": "", "-0": "", "123456789012345678901234567890": "123456789012345678901234567890",
		"1.5": "1.5", "0.1": "0.1", "1E5": "100000.0", "1e15": "1000000000000000.0", "1e16": "1e+16", "1.5e300": "1.5e+300",
		"0.0001": "0.0001", "0.00001": "1e-05", "-2.5e-7": "-2.5e-07", "0.0": "", "-0.0": "", "1e-400": "", "1e400": "inf",
		"-1e400": "-inf",
	} {
		if got := text(json.Number(value)); got != want {
			t.Errorf("%s is written %q, want %q", value, got, want)
		}
	}
	for _, c := range []struct {
		value any
		want  string
	}{{"tok", "tok"}, {true, "True"}, {false, ""}, {nil, ""}, {[]any{"tok"}, ""}, {map[string]any{"a": "tok"}, ""}} {
		if got := text(c.value); got != c.want {
			t.Errorf("%v is written %q, want %q", c.value, got, c.want)
		}
	}
}
