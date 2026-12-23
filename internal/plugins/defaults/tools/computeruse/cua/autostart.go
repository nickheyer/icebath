package cua

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"time"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// autostartTask is the Windows scheduled task name for the cua-driver service.
const autostartTask = "cua-driver-serve"

// taskCommands extracts Exec command paths from scheduled task XML in any namespace or encoding, returning false if parsing fails.
func taskCommands(raw []byte) ([]string, bool) {
	var r io.Reader = bytes.NewReader(raw)
	switch {
	case bytes.HasPrefix(raw, []byte{0xff, 0xfe}), bytes.HasPrefix(raw, []byte{'<', 0}):
		r = transform.NewReader(r, unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder())
	case bytes.HasPrefix(raw, []byte{0xfe, 0xff}), bytes.HasPrefix(raw, []byte{0, '<'}):
		r = transform.NewReader(r, unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewDecoder())
	case bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}):
		r = bytes.NewReader(raw[3:])
	}
	d := xml.NewDecoder(r)
	d.Strict = true
	d.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		l := strings.ToLower(label)
		if strings.HasPrefix(l, "utf-16") || l == "utf-8" || l == "us-ascii" || l == "ascii" {
			return input, nil
		}
		enc, err := htmlindex.Get(l)
		if err != nil {
			return nil, err
		}
		return transform.NewReader(input, enc.NewDecoder()), nil
	}
	type frame struct {
		name     string
		text     strings.Builder
		children bool
	}
	var stack []*frame
	var commands []string
	root := false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(stack) == 0 {
				if root {
					return nil, false
				}
				root = true
			} else {
				stack[len(stack)-1].children = true
			}
			stack = append(stack, &frame{name: t.Name.Local})
		case xml.CharData:
			if n := len(stack); n > 0 && !stack[n-1].children {
				stack[n-1].text.Write(t)
			}
		case xml.EndElement:
			n := len(stack)
			if top := stack[n-1]; top.name == "Command" && n >= 3 && stack[n-2].name == "Exec" {
				commands = append(commands, top.text.String())
			}
			stack = stack[:n-1]
		}
	}
	return commands, root
}

// autostartRegistered reports whether the Windows logon task points to this exact binary path.
func (d *Driver) autostartRegistered(cfg *config.Config, binary string) bool {
	if !windows || binary == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := proc.Helper(ctx, nil, "schtasks.exe", "/Query", "/TN", autostartTask, "/XML").Output()
	if err != nil {
		return false
	}
	commands, ok := taskCommands(out)
	if !ok {
		return false
	}
	for _, c := range commands {
		if strings.EqualFold(strings.Trim(strings.TrimSpace(c), `"`), binary) {
			return true
		}
	}
	return false
}

// psQuote wraps value in PowerShell single-quoted literal syntax.
func psQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// repairAutostart registers the Windows logon task for binary via an elevated driver invocation when autostart is enabled.
func (d *Driver) repairAutostart(ctx context.Context, cfg *config.Config, p Printer, binary string) bool {
	if !windows || !cfg.GetBool(cuconfig.Autostart) {
		return true
	}
	env := d.Env(cfg)
	key, _ := terminal.PathKey(env)
	resolved := packages.Which(binary, env[key])
	if resolved == "" {
		return false
	}
	if d.autostartRegistered(cfg, resolved) {
		return true
	}
	ps := packages.Lookup("powershell", env)
	p.Info("Setting up cua-driver to start when you sign in to Windows.")
	command := "$exe = " + psQuote(resolved) + "; $proc = Start-Process -FilePath $exe -ArgumentList @('autostart','enable') -Verb RunAs -Wait " +
		"-PassThru -ErrorAction Stop; exit $proc.ExitCode"
	out, err := run(ctx, []string{ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", command}, 300*time.Second, env, nil)
	if err != nil {
		if _, timedOut := errors.AsType[*timeoutError](err); timedOut {
			return p.fail("Setting up cua-driver to start when you sign in took too long.")
		}
		return p.fail("Could not set up cua-driver to start when you sign in: " + err.Error() + ".")
	}
	if out.code == 0 {
		return d.autostartRegistered(cfg, resolved)
	}
	p.Warning("Could not set up cua-driver to start when you sign in.")
	p.tail(out)
	p.Info("To do it yourself, run this in PowerShell as administrator: & " + psQuote(resolved) + " autostart enable")
	return false
}
