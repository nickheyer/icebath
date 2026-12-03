package logs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// What the terminal shows of the log is what On the terminal names, and left to itself the whole log while Detail keeps the records of
// debug or of a level below it; while it keeps fewer, nothing of a window or a command, and the warnings and errors of a process that
// serves every profile. A level is named by its value, or as a variable may hold it, by any word a log calls it by
func TestWhatTheTerminalShowsOfTheLog(t *testing.T) {
	for _, c := range []struct {
		detail, terminal string
		serving          bool
		want             zerolog.Level
	}{
		{logsconfig.Trace, "", false, zerolog.TraceLevel},
		{logsconfig.Trace, "", true, zerolog.TraceLevel},
		{"DEBUG", "", false, zerolog.DebugLevel},
		{"Warning", "", false, zerolog.Disabled},
		{logsconfig.Info, "WARNING", false, zerolog.WarnLevel},
		{logsconfig.Info, logsconfig.Trace, false, zerolog.TraceLevel},
		{logsconfig.Info, "OFF", true, zerolog.Disabled},
		{logsconfig.Info, "", false, zerolog.Disabled},
		{logsconfig.Warn, "", false, zerolog.Disabled},
		{logsconfig.Critical, "", false, zerolog.Disabled},
		{"", "", false, zerolog.Disabled},
		{logsconfig.Debug, "", false, zerolog.DebugLevel},
		{logsconfig.Debug, "no level", false, zerolog.DebugLevel},
		{logsconfig.Info, "no level", false, zerolog.Disabled},
		{logsconfig.Info, "", true, zerolog.WarnLevel},
		{logsconfig.Critical, "", true, zerolog.WarnLevel},
		{logsconfig.Debug, "", true, zerolog.DebugLevel},
		{logsconfig.Debug, logsconfig.Off, false, zerolog.Disabled},
		{logsconfig.Info, logsconfig.Off, true, zerolog.Disabled},
		{logsconfig.Debug, logsconfig.Warn, false, zerolog.WarnLevel},
		{logsconfig.Info, logsconfig.Debug, false, zerolog.DebugLevel},
		{logsconfig.Info, logsconfig.Info, true, zerolog.InfoLevel},
		{logsconfig.Error, logsconfig.Critical, false, zerolog.FatalLevel},
	} {
		if got := showing(c.detail, c.terminal, c.serving); got != c.want {
			t.Errorf("with Detail %q and On the terminal %q, serving %t, the terminal shows from %s, not %s", c.detail, c.terminal,
				c.serving, got, c.want)
		}
	}
}

// The log as a window takes it, over settings of the test's own, with a file in place of the terminal's error stream. The terminal shows
// nothing of the log as the settings come, whatever its weight; with Detail at debug it shows every record, those written before the
// settings were read too, but never one the person was told there already; what On the terminal names wins over that; and nothing is
// shown while the app draws. The files keep every record their level takes, whatever the terminal shows. A process that serves every
// profile shows its warnings and errors as the settings come, and nothing lighter
func TestTheTerminalShowsTheLogOnlyAsTheSettingsSay(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_LOG_LEVEL", "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	l := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	stream, err := os.Create(filepath.Join(dir, "terminal"))
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = stream
	t.Cleanup(func() {
		os.Stderr = was
		stream.Close()
		logx.Show(zerolog.Disabled)
	})
	// What the terminal was shown since the last look
	seen := 0
	shown := func() string {
		data, err := os.ReadFile(stream.Name())
		if err != nil {
			t.Fatal(err)
		}
		since := string(data[seen:])
		seen = len(data)
		return since
	}
	set := func(r *router, key, value string) {
		t.Helper()
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
		r.read()
	}
	if err := cfg.Set(logsconfig.Level, logsconfig.Debug); err != nil {
		t.Fatal(err)
	}
	log.Info().Msg("written before the settings were read")
	if said := shown(); said != "" {
		t.Fatalf("the terminal showed %q before the settings were read", said)
	}
	r := newRouter(l, false)
	back := r.take()
	t.Cleanup(func() {
		back()
		r.close()
	})
	log.Debug().Msg("a step")
	log.Warn().Bool(logx.Told, true).Msg("told on the terminal already")
	said := shown()
	for message, wanted := range map[string]bool{"written before the settings were read": true, "a step": true,
		"told on the terminal already": false} {
		if strings.Contains(said, message) != wanted {
			t.Errorf("with Detail at debug, shown is %t for %q: the terminal drew %q", !wanted, message, said)
		}
	}
	set(r, logsconfig.Level, logsconfig.Info)
	log.Info().Msg("what happens")
	log.Error().Msg("what failed")
	if said := shown(); said != "" {
		t.Errorf("as the settings come, the terminal drew %q", said)
	}
	set(r, logsconfig.Terminal, logsconfig.Warn)
	log.Info().Msg("what happens again")
	log.Warn().Msg("a warning asked for")
	if said := shown(); strings.Contains(said, "what happens again") || !strings.Contains(said, "a warning asked for") {
		t.Errorf("with On the terminal at warnings, the terminal drew %q", said)
	}
	r.terminal.Store(false)
	log.Warn().Msg("a warning under the app")
	r.terminal.Store(true)
	if said := shown(); said != "" {
		t.Errorf("while the app draws, the terminal drew %q", said)
	}
	set(r, logsconfig.Level, logsconfig.Debug)
	set(r, logsconfig.Terminal, logsconfig.Off)
	log.Error().Msg("what failed unseen")
	if said := shown(); said != "" {
		t.Errorf("with On the terminal at nothing, the terminal drew %q", said)
	}
	back()
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	kept, err := os.ReadFile(filepath.Join(l.FolderOf("default"), Main))
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"written before the settings were read", "a step", "told on the terminal already", "what happens",
		"what failed", "what happens again", "a warning asked for", "a warning under the app", "what failed unseen"} {
		if !strings.Contains(string(kept), message) {
			t.Errorf("the log of the profile does not keep %q", message)
		}
	}
	for key, value := range map[string]string{logsconfig.Level: logsconfig.Info, logsconfig.Terminal: logsconfig.Auto} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	server := newRouter(l, true)
	served := server.take()
	t.Cleanup(func() {
		served()
		server.close()
	})
	log.Info().Msg("what the server does")
	log.Warn().Msg("what the server warns of")
	if said := shown(); strings.Contains(said, "what the server does") || !strings.Contains(said, "what the server warns of") {
		t.Errorf("as the settings come, the terminal of a process that serves every profile drew %q", said)
	}
}
