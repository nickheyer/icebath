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

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the sign-ins saved in the user's own browser as a source of the vault, of its settings and of its handles
const loginsName = "browser"

const (
	// Longest one DevTools command of reading a saved password may take
	loginCall = 20 * time.Second
	// Longest wait for the sign-in form to render, and then for the browser to fill it
	formWait     = 6 * time.Second
	autofillWait = 6 * time.Second
	// Pause between two looks at the page while it renders or fills
	autofillPoll = 150 * time.Millisecond
	// Longest a copy of a sign-in store waits for another connection that holds it
	loginsCopyWait = 5 * time.Second
	// Folder of the profile copy that keeps the copies of its sign-in stores listing reads, which no browser ever opens
	loginsKept = ".icebath-logins"
	// Between the saved address and the saved username in a handle
	loginsSep = "\x1f"
)

// Sign-in stores of a Chromium profile: its own logins, then those of the account the browser is signed in to
var loginFiles = []string{"Login Data", "Login Data For Account"}

// The sign-ins the user's own browser saved, as a source of website accounts for the vault that only reads them
func (b *Browser) Logins() vault.Registrant {
	return vault.Backends{{Name: loginsName, Title: "Browser profile", Label: b.r.loginsTitle, Installed: b.r.loginsOn, Missing: b.r.loginsMissing,
		Open: func(cfg *config.Config) vault.Manager { return &profileLogins{r: b.r, cfg: cfg} }}}
}

// Whether the profile can read the sign-ins of its own browser now
func (r *registrant) loginsOn(cfg *config.Config) bool { return r.loginsMissing(cfg) == "" }

// Why the profile can't read the sign-ins of its own browser now and what to do, empty when it can
func (r *registrant) loginsMissing(cfg *config.Config) string {
	switch {
	case !realProfile(cfg):
		return "Turn on Profile in /browser to use the sign-ins saved in your own browser."
	case lightpanda(cfg):
		return realPrefix + "the Engine there is Lightpanda, which cannot open your own browser's profile. Set Engine to Chromium there to use " +
			"these sign-ins."
	}
	return unsupported(defaultSeen.get("", defaultChromium))
}

// Name of the source naming the default browser
func (r *registrant) loginsTitle(*config.Config) string {
	return "Browser profile: " + cmp.Or(productTitles[defaultSeen.get("", defaultChromium)], "Chromium")
}

// The sign-ins of the user's own browser for one profile. The browser decrypts its own store: listing reads the address and username a
// copy of the store keeps in plain text, and a password is what the browser fills into the login's own page
type profileLogins struct {
	r   *registrant
	cfg *config.Config
}

func (p *profileLogins) Ready() bool { return true }

func (p *profileLogins) Unlock(context.Context, string) (string, error) { return "", nil }

func (p *profileLogins) OTP(context.Context, string, string) (string, bool) { return "", false }

// Every web sign-in the browser saved, by the saved address and the username as saved. Listing never fails: a snapshot that can't be had
// lists nothing, and a later fill says why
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

// Password the browser fills in for the saved address and username, read back from the page it filled
func (p *profileLogins) Password(ctx context.Context, _ string, id string) (string, error) {
	address, username, _ := strings.Cut(id, loginsSep)
	origin, err := vault.NormalizeOrigin(address)
	if err != nil {
		origin = address
	}
	// The address opens in the user's own browser, which is given nothing but a web page
	if !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
		return "", errors.New("That is not a sign-in your browser saved for a website. Use browser_vault action=list for the saved ones.")
	}
	cdp, failure := p.r.realProfileCDP(ctx, p.cfg)
	if cdp == "" {
		return "", errors.New(cmp.Or(failure, "Profile is off in /browser, so the saved password can't be read."))
	}
	password, err := p.r.resolveLogin(ctx, p.cfg, cdp, address, origin, username)
	if err != nil {
		return "", err
	}
	if password == "" {
		return "", errors.New("The browser did not autofill a saved password for this login. It may have been removed, need a chooser (several " +
			"accounts on this site), redirect off its origin, or be unavailable in this session. Save it to the icebath vault, or sign in in the " +
			"browser.")
	}
	return password, nil
}

// Key of the default browser whose profile is copied, empty when it is no stable Chromium
func loginsBrowser() string {
	if browser := defaultSeen.get("", defaultChromium); browser != preRelease {
		return browser
	}
	return ""
}

// The profile copy whose sign-in stores belong to the source profile the settings select, made or made again first when it has none or
// those of another source. Empty when there is none to read, which never means another identity's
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
	// Stores of another source: the browser still running on them would be attached to as it is, so it stops and the copy is made anew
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

// False only when the copy was made from another source profile than the one the settings select now: no browser, no marker, a data
// folder or a source that can't be found all count as the same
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

// Source profile the copy was made from as its done marker names it, empty without a readable marker
func snapshotSource(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, doneMarker))
	if err != nil || !utf8.Valid(raw) {
		return ""
	}
	return strings.TrimSpace(string(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
}

// Folder of the copy that keeps the copies of the sign-in stores taken from the source profile, empty for no source. Each source has its
// own, so a store of one identity is never read as another's
func keptLogins(dir, source string) string {
	if source == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(source))
	return filepath.Join(dir, loginsKept, hex.EncodeToString(sum[:8]))
}

// The kept copies of the copy's sign-in stores for the source its done marker names, those that are there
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

// Whether the kept copy is newer than the store and the journals its writes go to. The shared memory beside it changes on a read too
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

// Copies the copy's sign-in stores to where listing reads them, for the source profile they came from, while no browser has the copy
// open. A store the copy lacks goes from there too, and so do the copies of every other source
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
	// A copy a stopped run left half made, with its journals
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

// Takes the copy's sign-in stores again while no browser has the copy open and no launch on it runs, so what the browser on the copy
// saved since shows. Nothing while one does: its store is never opened beside it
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

// One saved sign-in: the address it was saved on and the username as saved
type savedLogin struct{ url, username string }

// Every saved sign-in of the kept stores that the user did not exclude, the first of each address and username, in their order. Only the
// plain text columns are read, never the encrypted password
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

// Saved sign-ins of one kept store, none when it can't be opened or read whole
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

// Finds the sign-in form's password field and the username field of its form among the visible inputs: one with a username hint before
// the password, else the last before it, else the first hinted anywhere, else the first filled, else the first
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

// Centre of the field a click makes the browser offer its saved sign-in on, the username field or else the password field. Null until a
// password field renders. The answer is a null-prototype literal, never built by a function the page can replace
const fieldPointJS = "(() => {" +
	formHelperJS +
	" if (!pw) return null;" +
	" const target = usernameFor(pw) || pw;" +
	" const r = target.getBoundingClientRect();" +
	" return { __proto__: null, x: r.x + r.width / 2, y: r.y + r.height / 2 };" +
	"})()"

// The filled password, the username of its form and the page's own origin, read in one evaluation so no redirect comes between them. The
// answer is a null-prototype literal and the origin is read from window.location, which no page can forge, so a page another site's
// redirect landed on can't answer for the saved origin through a JSON.stringify or String of its own
const readPasswordJS = "(() => {" +
	formHelperJS +
	" const u = usernameFor(pw);" +
	" return { __proto__: null, password: pw ? '' + (pw.value || '') : ''," +
	"   username: u ? '' + (u.value || '') : '', origin: '' + window.location.origin }; })()"

// Failure of a step of reading a saved password from the user's own browser, its cause logged
func loginStep(step string, err error) error {
	log.Debug().Msgf("real-profile logins: the browser %s: %s", step, err)
	return fmt.Errorf("Your browser %s, so the saved password could not be read. Try again, or sign in in the browser.", step)
}

// Waits the pause, false when the context ends first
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

// Whether the page's origin is the saved one, both read as the vault reads an origin. One it can't read is never the same
func sameOrigin(page, saved string) bool {
	a, err := vault.NormalizeOrigin(page)
	if err != nil {
		return false
	}
	b, err := vault.NormalizeOrigin(saved)
	return err == nil && a == b
}

// Password the browser on the user's own profile fills into the saved address, in a tab of its own that is closed on every exit. A trusted
// click on the form makes the browser fill it. Empty when nothing fills, the page left the saved origin, or the username filled is not
// the saved one: a blank saved username takes a blank filled one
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
		return "", loginStep("did not open the sign-in page", errors.New("Target.createTarget answered no targetId"))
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
		return "", loginStep("did not open the sign-in page", errors.New("Target.attachToTarget answered no sessionId"))
	}
	session := attached.SessionID
	for _, method := range []string{"Page.enable", "Runtime.enable"} {
		if _, err := call(method, nil, session); err != nil {
			return "", loginStep("stopped answering on the sign-in page", err)
		}
	}
	// Value a page script answered, nil while it threw or the page navigated away under it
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
		log.Debug().Msgf("real-profile logins: the browser filled no saved password on %s", origin)
		return "", nil
	}
	if page, _ := read["origin"].(string); !sameOrigin(page, origin) {
		log.Debug().Msgf("real-profile logins: the sign-in page of %s moved to %s", origin, page)
		return "", nil
	}
	if got, _ := read["username"].(string); got != username {
		log.Debug().Msgf("real-profile logins: the browser filled another account than the saved one on %s", origin)
		return "", nil
	}
	return password, nil
}

// Closes the tab a password was read in, over the connection of the read or a fresh one when that dropped. A failure is only logged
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
