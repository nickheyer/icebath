package meet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/browser"
)

// Longest one command to the browser takes
const callLimit = 30 * time.Second

// The page of the call in the bot's browser, driven over DevTools as alpha's small Playwright drove it
type page struct {
	dt      *browser.DevTools
	target  string
	session string
	closed  atomic.Bool
	unsub   func()
}

// One command on the page's session
func (p *page) call(method string, params any) (json.RawMessage, error) {
	return p.dt.Within(method, params, p.session, callLimit)
}

// Opens a page in the browser's own profile, so a signed in one keeps its sign-in, with the microphone and camera granted to Meet, the
// viewport and agent of alpha's bot, and the scripts that must run before Meet's own put in
func open(dt *browser.DevTools, before []string) (*page, error) {
	if _, err := dt.Within("Browser.grantPermissions", map[string]any{"origin": "https://meet.google.com",
		"permissions": []string{"audioCapture", "videoCapture"}}, "", callLimit); err != nil {
		return nil, err
	}
	raw, err := dt.Within("Target.createTarget", map[string]any{"url": "about:blank"}, "", callLimit)
	if err != nil {
		return nil, err
	}
	var made struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(raw, &made); err != nil {
		return nil, err
	}
	raw, err = dt.Within("Target.attachToTarget", map[string]any{"targetId": made.TargetID, "flatten": true}, "", callLimit)
	if err != nil {
		return nil, err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &attached); err != nil || attached.SessionID == "" {
		return nil, errors.New("The browser did not attach to the page it opened.")
	}
	p := &page{dt: dt, target: made.TargetID, session: attached.SessionID}
	p.unsub = dt.On(p.watch)
	steps := []struct {
		method string
		params map[string]any
	}{
		{"Page.enable", map[string]any{}},
		{"Runtime.enable", map[string]any{}},
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 800, "deviceScaleFactor": 1, "mobile": false}},
		{"Emulation.setUserAgentOverride", map[string]any{"userAgent": userAgent, "acceptLanguage": "en-US"}},
	}
	for _, script := range before {
		steps = append(steps, struct {
			method string
			params map[string]any
		}{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": script}})
	}
	for _, step := range steps {
		if _, err := p.call(step.method, step.params); err != nil {
			p.close()
			return nil, err
		}
	}
	return p, nil
}

// Follows the loss of the page
func (p *page) watch(ev browser.Event) {
	switch ev.Method {
	case "Target.detachedFromTarget":
		var d struct {
			SessionID string `json:"sessionId"`
			TargetID  string `json:"targetId"`
		}
		if json.Unmarshal(ev.Params, &d) == nil && (d.SessionID == p.session || d.TargetID == p.target) {
			p.closed.Store(true)
		}
	case "Target.targetDestroyed", "Target.targetCrashed":
		var d struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(ev.Params, &d) == nil && d.TargetID == p.target {
			p.closed.Store(true)
		}
	case "Inspector.detached", "Inspector.targetCrashed":
		if ev.SessionID == p.session {
			p.closed.Store(true)
		}
	}
}

// Whether the page or the connection to the browser is gone
func (p *page) gone() bool {
	return p.closed.Load() || !p.dt.Alive()
}

// Closes the page
func (p *page) close() {
	if p.unsub != nil {
		p.unsub()
	}
	if !p.gone() {
		p.dt.Within("Target.closeTarget", map[string]any{"targetId": p.target}, "", 5*time.Second)
	}
	p.closed.Store(true)
}

// Goes to the address and waits for its document to load, within the time given
func (p *page) navigate(address string, timeout time.Duration) error {
	loaded := make(chan struct{}, 1)
	stop := p.dt.On(func(ev browser.Event) {
		if ev.SessionID == p.session && ev.Method == "Page.domContentEventFired" {
			select {
			case loaded <- struct{}{}:
			default:
			}
		}
	})
	defer stop()
	raw, err := p.dt.Within("Page.navigate", map[string]any{"url": address}, p.session, timeout)
	if err != nil {
		return err
	}
	var nav struct {
		ErrorText string `json:"errorText"`
		LoaderID  string `json:"loaderId"`
	}
	if err := json.Unmarshal(raw, &nav); err != nil {
		return err
	}
	if nav.ErrorText != "" {
		return fmt.Errorf("The page did not open: %s.", nav.ErrorText)
	}
	if nav.LoaderID == "" {
		return nil
	}
	select {
	case <-loaded:
		return nil
	case <-p.dt.Done():
		return errors.New("The browser closed while the page opened.")
	case <-time.After(timeout):
		return fmt.Errorf("The page did not load within %s.", timeout)
	}
}

// Runs a script in the page and gives back its value, a promise waited for
func (p *page) evaluate(script string) (any, error) {
	raw, err := p.call("Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true, "awaitPromise": true, "userGesture": true})
	if err != nil {
		return nil, err
	}
	var out struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.ExceptionDetails != nil {
		if out.ExceptionDetails.Exception.Description != "" {
			return nil, errors.New(out.ExceptionDetails.Exception.Description)
		}
		return nil, errors.New(out.ExceptionDetails.Text)
	}
	if len(out.Result.Value) == 0 {
		return nil, nil
	}
	var value any
	if err := json.Unmarshal(out.Result.Value, &value); err != nil {
		return nil, err
	}
	return value, nil
}

// Whether a script answered true, false for any failure of it
func (p *page) probe(script string) bool {
	value, err := p.evaluate(script)
	on, _ := value.(bool)
	return err == nil && on
}

// Text a script answered, empty for any failure of it
func (p *page) word(script string) string {
	value, err := p.evaluate(script)
	text, _ := value.(string)
	if err != nil {
		return ""
	}
	return text
}

// An element of the page as a locator names it: by CSS, or by its role and accessible name
type locator struct {
	p    *page
	spec map[string]any
}

func (p *page) css(selector string) locator {
	return locator{p: p, spec: map[string]any{"kind": "css", "css": selector}}
}

func (p *page) role(role, name string) locator {
	return locator{p: p, spec: map[string]any{"kind": "role", "role": role, "name": name, "exact": false}}
}

// Runs one step of the resolver on the locator's first element
func (l locator) run(op string) (any, error) {
	spec, _ := json.Marshal(l.spec)
	return l.p.evaluate("(" + locatorJS + ")(" + string(spec) + ", " + strconv.Quote(op) + ")")
}

// Whether the first element the locator names is there and shows
func (l locator) visible() bool {
	value, err := l.run("visible")
	shown, _ := value.(bool)
	return err == nil && shown
}

// Retries the step until the element can take it or the time runs out, then acts on it
func (l locator) until(op string, timeout time.Duration, act func(result map[string]any) error) error {
	deadline := time.Now().Add(timeout)
	reason := "no element"
	for {
		value, err := l.run(op)
		if err != nil {
			return err
		}
		result, _ := value.(map[string]any)
		if ok, _ := result["ok"].(bool); ok {
			return act(result)
		}
		if said, _ := result["reason"].(string); said != "" {
			reason = said
		}
		if l.p.gone() {
			return errors.New("The page of the call closed.")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Nothing could be clicked there within %s (%s).", timeout, reason)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Clicks the middle of the first element the locator names with the mouse, once it can be clicked
func (l locator) click(timeout time.Duration) error {
	return l.until("point", timeout, func(result map[string]any) error {
		x, _ := result["x"].(float64)
		y, _ := result["y"].(float64)
		for _, event := range []map[string]any{
			{"type": "mouseMoved", "x": x, "y": y, "button": "none", "buttons": 0},
			{"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": 1},
			{"type": "mouseReleased", "x": x, "y": y, "button": "left", "buttons": 0, "clickCount": 1},
		} {
			if _, err := l.p.call("Input.dispatchMouseEvent", event); err != nil {
				return err
			}
		}
		return nil
	})
}

// Puts text into the first element the locator names in place of what it holds, as a person types it
func (l locator) fill(value string, timeout time.Duration) error {
	return l.until("fill", timeout, func(map[string]any) error {
		if value != "" {
			_, err := l.p.call("Input.insertText", map[string]any{"text": value})
			return err
		}
		for _, kind := range []string{"keyDown", "keyUp"} {
			if _, err := l.p.call("Input.dispatchKeyEvent", map[string]any{"type": kind, "key": "Delete", "code": "Delete",
				"windowsVirtualKeyCode": 46}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Presses Enter in the page, as a person sends what they typed
func (p *page) enter() error {
	for _, kind := range []string{"keyDown", "keyUp"} {
		event := map[string]any{"type": kind, "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13}
		if kind == "keyDown" {
			event["text"] = "\r"
		}
		if _, err := p.call("Input.dispatchKeyEvent", event); err != nil {
			return err
		}
	}
	return nil
}

// Whether the browser holds a Google sign-in: a session cookie of google.com. An error when its cookies could not be read, which says
// nothing of a sign-in
func signedIn(ctx context.Context, dt *browser.DevTools) (bool, error) {
	raw, err := dt.Call(ctx, "Storage.getCookies", map[string]any{}, "")
	if err != nil {
		return false, err
	}
	var out struct {
		Cookies []struct {
			Name   string `json:"name"`
			Domain string `json:"domain"`
		} `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return false, err
	}
	for _, cookie := range out.Cookies {
		if (cookie.Name == "SID" || cookie.Name == "__Secure-1PSID") && (cookie.Domain == ".google.com" || cookie.Domain == "google.com") {
			return true, nil
		}
	}
	return false, nil
}
