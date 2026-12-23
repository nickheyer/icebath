package tools

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// loginsName is the vault source key for saved browser logins.
const loginsName = "browser"

const (
	// Maximum timeout for a single DevTools command while reading a saved password.
	loginCall = 20 * time.Second
	// Maximum wait for the sign-in form to render and autofill.
	formWait     = 6 * time.Second
	autofillWait = 6 * time.Second
	// Polling interval while waiting for form rendering or autofill.
	autofillPoll = 150 * time.Millisecond
	// Maximum lock wait when copying a SQLite login database.
	loginsCopyWait = 5 * time.Second
	// Subdirectory holding read-only copies of SQLite login databases.
	loginsKept = ".icebath-logins"
	// Delimiter between URL and username in a login item ID.
	loginsSep = "\x1f"
)

// loginFiles lists Chromium SQLite login database filenames.
var loginFiles = []string{"Login Data", "Login Data For Account"}

// Logins registers the user's browser profile as a read-only vault login source.
func (b *Browser) Logins() vault.Registrant {
	return vault.Backends{{Name: loginsName, Title: "Browser profile", Label: b.r.loginsTitle, Installed: b.r.loginsOn, Missing: b.r.loginsMissing,
		Open: func(cfg *config.Config) vault.Manager { return &profileLogins{r: b.r, cfg: cfg} }}}
}

// loginsOn reports whether saved browser logins are available for cfg.
func (r *registrant) loginsOn(cfg *config.Config) bool { return r.loginsMissing(cfg) == "" }

// loginsMissing explains why saved browser logins are unavailable, or returns "".
func (r *registrant) loginsMissing(cfg *config.Config) string {
	switch {
	case !realProfile(cfg):
		return "Turn on " + browserconfig.UseRealProfile + " to use the sign-ins saved in your own browser."
	case lightpanda(cfg):
		return realPrefix + "the Engine there is Lightpanda, which cannot open your own browser's profile. Set Engine to Chromium there to use " +
			"these sign-ins."
	}
	return unsupported(defaultSeen.get("", defaultChromium))
}

// loginsTitle returns the vault source display title for the default Chromium browser.
func (r *registrant) loginsTitle(*config.Config) string {
	return "Browser profile: " + cmp.Or(productTitle(defaultSeen.get("", defaultChromium)), "Chromium")
}

// profileLogins reads saved logins from a snapshot of the user's browser profile and resolves passwords via browser autofill.
type profileLogins struct {
	r   *registrant
	cfg *config.Config
}

func (p *profileLogins) Ready() bool { return true }

func (p *profileLogins) Unlock(context.Context, string) (string, error) { return "", nil }

func (p *profileLogins) OTP(context.Context, string, string) (string, bool) { return "", false }

// Items returns saved web sign-ins from the profile snapshot, returning an empty slice if snapshots are unavailable.
func (p *profileLogins) Items(ctx context.Context, _ string) ([]vault.Item, error) {
	out := []vault.Item{}
	dir := p.r.ensureSnapshot(ctx, p.cfg)
	if dir == "" {
		return out, nil
	}
	seen := map[string]bool{}
	for _, saved := range readLogins(ctx, dir) {
		address := strings.TrimSpace(saved.url)
		origin, err := vault.NormalizeOrigin(address)
		if err != nil || !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
			continue
		}
		id := address + loginsSep + saved.username
		if seen[id] {
			continue
		}
		seen[id] = true
		_, label, _ := strings.Cut(origin, "://")
		if shown := strings.TrimSpace(saved.username); shown != "" {
			label += " (" + shown + ")"
		}
		item := vault.Item{ID: id, Kind: "login", Label: label, Origin: origin, Origins: []string{origin}}
		if saved.username != "" {
			item.IdentifierType, item.Identifier = "username", saved.username
		}
		out = append(out, item)
	}
	return out, nil
}

// Password resolves the saved password for id by opening the login page and reading browser autofill.
func (p *profileLogins) Password(ctx context.Context, _ string, id string) (string, error) {
	address, username, _ := strings.Cut(id, loginsSep)
	origin, err := vault.NormalizeOrigin(address)
	if err != nil {
		origin = address
	}
	// Only open HTTP/HTTPS URLs in the user's browser.
	if !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
		return "", errors.New("That is not a saved website login. Use browser_vault action=list to see saved logins.")
	}
	cdp, failure := p.r.realProfileCDP(ctx, p.cfg)
	if cdp == "" {
		return "", errors.New(cmp.Or(failure, browserconfig.UseRealProfile+" is off, so the saved password can't be read."))
	}
	password, err := p.r.resolveLogin(ctx, p.cfg, cdp, address, origin, username)
	if err != nil {
		return "", err
	}
	if password == "" {
		return "", errors.New("The browser did not autofill a saved password for this login. It may have been removed, require an account chooser " +
			"(multiple accounts on this site), redirect off-origin, or be unavailable in this session. Save it to the icebath vault, or sign in in the " +
			"browser.")
	}
	return password, nil
}

// loginsBrowser returns the default Chromium product key, or "" for pre-release channels.
func loginsBrowser() string {
	if browser := defaultSeen.get("", defaultChromium); browser != preRelease {
		return browser
	}
	return ""
}

// ensureSnapshot returns a snapshot directory matching the configured source profile, refreshing or rebuilding it as needed.
func (r *registrant) ensureSnapshot(ctx context.Context, cfg *config.Config) string {
	browser := loginsBrowser()
	dir := ""
	if browser != "" {
		dir = copyDir(cfg, browser)
		refreshLogins(ctx, dir)
	}
	present := dir != "" && len(loginStores(dir)) > 0
	if present && r.snapshotMatches(cfg, browser, dir) {
		return dir
	}
	// Stop any browser running on an outdated source snapshot before rebuilding it.
	mismatch := present
	if mismatch {
		r.stopBrowser(cfg, realProfileKey(cfg))
	}
	if _, failure := r.realProfileCDP(ctx, cfg); failure != "" {
		log.Debug().Msgf("real-profile logins: snapshot preparation failed: %s", failure)
	}
	if browser = loginsBrowser(); browser == "" {
		return ""
	}
	dir = copyDir(cfg, browser)
	if len(loginStores(dir)) == 0 || mismatch && !r.snapshotMatches(cfg, browser, dir) {
		return ""
	}
	return dir
}

// snapshotMatches reports whether dir matches the currently configured source profile.
func (r *registrant) snapshotMatches(cfg *config.Config, browser, dir string) bool {
	if browser == "" {
		return true
	}
	taken := snapshotSource(dir)
	if taken == "" {
		return true
	}
	src := realDataDir(browser)
	if src == "" {
		return true
	}
	current, failure := sourceProfile(cfg, src)
	if failure != "" || current == "" {
		return true
	}
	return taken == current
}

// snapshotSource reads the source profile name recorded in the snapshot's completion marker.
func snapshotSource(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, doneMarker))
	if err != nil || !utf8.Valid(raw) {
		return ""
	}
	return strings.TrimSpace(string(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
}

// keptLogins returns the per-source directory holding copied SQLite login databases.
func keptLogins(dir, source string) string {
	if source == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(source))
	return filepath.Join(dir, loginsKept, hex.EncodeToString(sum[:8]))
}

// loginStores returns existing copied SQLite login database paths for the snapshot's source profile.
func loginStores(dir string) []string {
	kept := keptLogins(dir, snapshotSource(dir))
	if kept == "" {
		return nil
	}
	var out []string
	for _, name := range loginFiles {
		if path := filepath.Join(kept, name); fsx.IsFile(path) {
			out = append(out, path)
		}
	}
	return out
}

// keptFresh reports whether kept is newer than store and its SQLite write-ahead journals.
func keptFresh(store, kept string) bool {
	info, err := os.Stat(kept)
	if err != nil {
		return false
	}
	for _, path := range []string{store, store + "-wal", store + "-journal"} {
		if from, err := os.Stat(path); err == nil && !info.ModTime().After(from.ModTime()) {
			return false
		}
	}
	return true
}

// keepLogins copies Login Data databases into kept while no browser holds the profile open, pruning stale sources.
func keepLogins(ctx context.Context, dir, source string) {
	kept := keptLogins(dir, source)
	if kept == "" {
		return
	}
	if err := os.MkdirAll(kept, 0o700); err != nil {
		log.Debug().Msgf("real-profile logins: could not make %s: %s", kept, err)
		return
	}
	secure(filepath.Dir(kept), false)
	secure(kept, false)
	// Remove any incomplete staged files left by an interrupted run.
	if staged, err := os.ReadDir(kept); err == nil {
		for _, entry := range staged {
			if strings.HasPrefix(entry.Name(), ".") {
				os.Remove(filepath.Join(kept, entry.Name()))
			}
		}
	}
	for _, name := range loginFiles {
		store, copied := filepath.Join(dir, "Default", name), filepath.Join(kept, name)
		if !fsx.IsFile(store) {
			sqlitex.Remove(copied)
			continue
		}
		if keptFresh(store, copied) {
			continue
		}
		staged := filepath.Join(kept, "."+strs.Random(8)+".new")
		if err := sqlitex.Copy(ctx, store, staged, loginsCopyWait); err != nil {
			log.Debug().Msgf("real-profile logins: could not copy %s: %s", store, err)
			continue
		}
		if err := os.Rename(staged, copied); err != nil {
			sqlitex.Remove(staged)
			log.Debug().Msgf("real-profile logins: could not keep the copy of %s: %s", store, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(kept))
	for _, entry := range entries {
		if entry.Name() != filepath.Base(kept) {
			os.RemoveAll(filepath.Join(filepath.Dir(kept), entry.Name()))
		}
	}
}

// refreshLogins updates the kept login database copies if no browser is using the snapshot.
func refreshLogins(ctx context.Context, dir string) {
	source := snapshotSource(dir)
	if source == "" {
		return
	}
	state := sharedStateDir(dir)
	if state == "" {
		return
	}
	held, unlock, err := recordsLock(state, false)
	if err != nil || !held {
		return
	}
	defer unlock()
	if _, open := liveLocalHolder(dir); open {
		return
	}
	if _, open := foreignHolder(dir); open {
		return
	}
	keepLogins(ctx, dir, source)
}

// savedLogin holds a saved URL and username from a Chromium login database.
type savedLogin struct{ url, username string }

// readLogins returns deduplicated non-excluded saved logins from kept stores without reading encrypted password blobs.
func readLogins(ctx context.Context, dir string) []savedLogin {
	var out []savedLogin
	seen := map[savedLogin]bool{}
	for _, store := range loginStores(dir) {
		for _, saved := range readStore(ctx, store) {
			if saved.url != "" && !seen[saved] {
				seen[saved] = true
				out = append(out, saved)
			}
		}
	}
	return out
}

// readStore reads non-excluded URL and username pairs from a single SQLite login database.
func readStore(ctx context.Context, store string) []savedLogin {
	uri, err := sqlitex.URI(store, "mode=ro&immutable=1")
	if err != nil {
		log.Debug().Msgf("real-profile logins: cannot open %s: %s", store, err)
		return nil
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		log.Debug().Msgf("real-profile logins: cannot open %s: %s", store, err)
		return nil
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT origin_url, username_value FROM logins WHERE blacklisted_by_user = 0 AND origin_url <> ''")
	if err != nil {
		log.Debug().Msgf("real-profile logins: cannot query %s: %s", store, err)
		return nil
	}
	defer rows.Close()
	var out []savedLogin
	for rows.Next() {
		var address, username sql.NullString
		if err := rows.Scan(&address, &username); err != nil {
			log.Debug().Msgf("real-profile logins: cannot query %s: %s", store, err)
			return nil
		}
		out = append(out, savedLogin{url: address.String, username: username.String})
	}
	if err := rows.Err(); err != nil {
		log.Debug().Msgf("real-profile logins: cannot query %s: %s", store, err)
		return nil
	}
	return out
}

// formHelperJS locates the visible password input and its associated username input inside the form.
const formHelperJS = "const texty = el => {" +
	"  if (!el || el.tagName !== 'INPUT') return false;" +
	"  const t = (el.type || 'text').toLowerCase();" +
	"  return !['password','hidden','submit','button','checkbox','radio','image','file','range','color'].includes(t);" +
	"};" +
	"const visible = el => {" +
	"  if (!el) return false;" +
	"  const r = el.getBoundingClientRect();" +
	"  if (r.width <= 0 || r.height <= 0) return false;" +
	"  const win = el.ownerDocument && el.ownerDocument.defaultView;" +
	"  const s = win ? win.getComputedStyle(el) : null;" +
	"  return !s || (s.visibility !== 'hidden' && s.display !== 'none');" +
	"};" +
	"const usernameHint = el => {" +
	"  const ac = (el.getAttribute('autocomplete') || '').toLowerCase().split(/\\s+/);" +
	"  if (ac.includes('username')) return true;" +
	"  if ((el.type || '').toLowerCase() === 'email') return true;" +
	"  return /user|email|login/.test(((el.name || '') + ' ' + (el.id || '')).toLowerCase());" +
	"};" +
	"const pwFields = Array.from(document.querySelectorAll('input[type=password]'))" +
	"  .filter(visible);" +
	"const pw = pwFields.find(p => p.value) || pwFields[0] || null;" +
	"const usernameFor = p => {" +
	"  if (!p) return null;" +
	"  const form = p.form;" +
	"  const scope = form ? Array.from(form.elements) : Array.from(document.querySelectorAll('input'));" +
	"  const idx = scope.indexOf(p);" +
	"  const cutoff = idx < 0 ? scope.length : idx;" +
	"  const eligible = scope.filter(e => texty(e) && visible(e));" +
	"  const before = eligible.filter(e => scope.indexOf(e) < cutoff);" +
	"  const hintedBefore = before.filter(usernameHint);" +
	"  if (hintedBefore.length) return hintedBefore[hintedBefore.length - 1];" +
	"  if (before.length) return before[before.length - 1];" +
	"  const hintedAny = eligible.filter(usernameHint);" +
	"  if (hintedAny.length) return hintedAny[0];" +
	"  const filled = eligible.filter(e => e.value);" +
	"  if (filled.length) return filled[0];" +
	"  return eligible.length ? eligible[0] : null;" +
	"};"

// fieldPointJS returns the center coordinates of the target login field for triggering autofill, using null-prototype objects.
const fieldPointJS = "(() => {" +
	formHelperJS +
	" if (!pw) return null;" +
	" const target = usernameFor(pw) || pw;" +
	" const r = target.getBoundingClientRect();" +
	" return { __proto__: null, x: r.x + r.width / 2, y: r.y + r.height / 2 };" +
	"})()"

// readPasswordJS atomically reads the filled password, username, and window.location.origin using null-prototype objects.
const readPasswordJS = "(() => {" +
	formHelperJS +
	" const u = usernameFor(pw);" +
	" return { __proto__: null, password: pw ? '' + (pw.value || '') : ''," +
	"   username: u ? '' + (u.value || '') : '', origin: '' + window.location.origin }; })()"

// loginStep logs an internal login resolution error and returns a user-facing failure.
func loginStep(step string, err error) error {
	log.Debug().Msgf("real-profile logins: the browser %s: %s", step, err)
	return fmt.Errorf("Your browser %s, so the saved password could not be read. Try again, or sign in in the browser.", step)
}

// loginPause sleeps for d or returns false if ctx is canceled.
func loginPause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// sameOrigin reports whether page and saved normalize to the same vault origin.
func sameOrigin(page, saved string) bool {
	a, err := vault.NormalizeOrigin(page)
	if err != nil {
		return false
	}
	b, err := vault.NormalizeOrigin(saved)
	return err == nil && a == b
}

// resolveLogin opens navURL in a temporary tab, clicks the login field to trigger autofill, and returns the password if origin and username match.
func (r *registrant) resolveLogin(ctx context.Context, cfg *config.Config, cdp, navURL, origin, username string) (string, error) {
	dialing, cancel := context.WithTimeout(ctx, loginCall)
	conn, err := browser.Dial(dialing, cfg.Getenv, cdp, 0)
	cancel()
	if err != nil {
		return "", loginStep("could not be reached", err)
	}
	defer conn.Close()
	call := func(method string, params map[string]any, session string) (json.RawMessage, error) {
		calling, cancel := context.WithTimeout(ctx, loginCall)
		defer cancel()
		return conn.Call(calling, method, params, session)
	}
	raw, err := call("Target.createTarget", map[string]any{"url": navURL}, "")
	if err != nil {
		return "", loginStep("did not open the sign-in page", err)
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if json.Unmarshal(raw, &created) != nil || created.TargetID == "" {
		return "", loginStep("did not open the sign-in page", errors.New("Target.createTarget did not return targetId"))
	}
	defer closeTab(ctx, cfg, conn, cdp, created.TargetID)
	raw, err = call("Target.attachToTarget", map[string]any{"targetId": created.TargetID, "flatten": true}, "")
	if err != nil {
		return "", loginStep("did not open the sign-in page", err)
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(raw, &attached) != nil || attached.SessionID == "" {
		return "", loginStep("did not open the sign-in page", errors.New("Target.attachToTarget did not return sessionId"))
	}
	session := attached.SessionID
	for _, method := range []string{"Page.enable", "Runtime.enable"} {
		if _, err := call(method, nil, session); err != nil {
			return "", loginStep("stopped answering on the sign-in page", err)
		}
	}
	// evaluate runs expression and returns its value, ignoring page-level protocol errors during navigation.
	evaluate := func(expression string) (any, error) {
		raw, err := call("Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true}, session)
		var protocol *browser.ProtocolError
		if errors.As(err, &protocol) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var answer struct {
			Result struct {
				Value any `json:"value"`
			} `json:"result"`
		}
		json.Unmarshal(raw, &answer)
		return answer.Result.Value, nil
	}
	stopped := errors.New("The fill was stopped before the browser filled in the saved password.")
	var x, y float64
	for deadline := time.Now().Add(formWait); ; {
		value, err := evaluate(fieldPointJS)
		if err != nil {
			return "", loginStep("stopped answering on the sign-in page", err)
		}
		if value != nil {
			point, _ := value.(map[string]any)
			var isX, isY bool
			x, isX = point["x"].(float64)
			y, isY = point["y"].(float64)
			if !isX || !isY {
				return "", nil
			}
			break
		}
		if !time.Now().Before(deadline) {
			log.Debug().Msgf("real-profile logins: no sign-in form rendered on %s", origin)
			return "", nil
		}
		if !loginPause(ctx, autofillPoll) {
			return "", stopped
		}
	}
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		params := map[string]any{"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1}
		if _, err := call("Input.dispatchMouseEvent", params, session); err != nil {
			return "", loginStep("stopped answering on the sign-in page", err)
		}
	}
	var filled map[string]any
	for deadline := time.Now().Add(autofillWait); ; {
		value, err := evaluate(readPasswordJS)
		if err != nil {
			return "", loginStep("stopped answering on the sign-in page", err)
		}
		if value != nil {
			read, isRead := value.(map[string]any)
			if !isRead {
				return "", nil
			}
			filled = read
			if password, _ := read["password"].(string); password != "" {
				break
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		if !loginPause(ctx, autofillPoll) {
			return "", stopped
		}
	}
	read := filled
	password, _ := read["password"].(string)
	if password == "" {
		log.Debug().Msgf("real-profile logins: browser did not autofill a password on %s", origin)
		return "", nil
	}
	if page, _ := read["origin"].(string); !sameOrigin(page, origin) {
		log.Debug().Msgf("real-profile logins: sign-in page for %s navigated to %s", origin, page)
		return "", nil
	}
	if got, _ := read["username"].(string); got != username {
		log.Debug().Msgf("real-profile logins: browser autofilled a different account on %s", origin)
		return "", nil
	}
	return password, nil
}

// closeTab closes the temporary autofill tab over conn or a fresh connection, logging any failure.
func closeTab(ctx context.Context, cfg *config.Config, conn *browser.DevTools, cdp, target string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loginCall)
	defer cancel()
	if !conn.Alive() {
		fresh, err := browser.Dial(ctx, cfg.Getenv, cdp, 0)
		if err != nil {
			log.Debug().Msgf("real-profile logins: could not close autofill tab %s: %s", target, err)
			return
		}
		defer fresh.Close()
		conn = fresh
	}
	if _, err := conn.Call(ctx, "Target.closeTarget", map[string]any{"targetId": target}, ""); err != nil {
		log.Debug().Msgf("real-profile logins: could not close autofill tab %s: %s", target, err)
	}
}
