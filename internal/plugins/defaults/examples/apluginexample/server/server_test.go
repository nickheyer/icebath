package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	apluginexampleconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample/config"
	apluginexamplev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/apluginexample/v1"
)

// The greeting is answered as the settings write it, every ${NAME} kept, never as the value of the variable it names
func TestTheGreetingIsAnsweredAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	apluginexampleconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_GREETING", "a-greeting-never-shown")
	if err := cfg.Set(apluginexampleconfig.Greeting, "hi ${ICEBATH_TEST_GREETING}"); err != nil {
		t.Fatal(err)
	}
	answer, err := (&service{config: cfg}).Greet(context.Background(), &apluginexamplev1.GreetRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if answer.GetGreeting() != "hi ${ICEBATH_TEST_GREETING}" {
		t.Fatalf("the greeting is %q", answer.GetGreeting())
	}
}
