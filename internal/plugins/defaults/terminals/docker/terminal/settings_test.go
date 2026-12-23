package terminal

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// settled creates a temporary config with Sandbox and Docker sections on the default profile and cleared env vars.
func settled(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, variable := range []string{"TERMINAL_DOCKER_IMAGE", "TERMINAL_DOCKER_VOLUMES", "TERMINAL_DOCKER_EXTRA_ARGS",
		"TERMINAL_DOCKER_SHM_SIZE", "TERMINAL_DOCKER_NETWORK", "TERMINAL_DOCKER_FORWARD_ENV", "TERMINAL_DOCKER_ENV", "TERMINAL_DOCKER_SHARED_CONTAINER_KEY",
		"TERMINAL_CONTAINER_CPU", "TERMINAL_CONTAINER_MEMORY", "TERMINAL_CONTAINER_DISK", "TERMINAL_CWD", "ICEBATH_DOCKER_BINARY"} {
		t.Setenv(variable, "")
	}
	cfg := config.New(dir)
	terminalconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	dockerconfig.Register(cfg)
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
	return cfg
}

// Verify that options use expanded variable values while user-facing logs and errors preserve raw ${NAME} expressions.
func TestWhatTheSettingsGaveIsToldAsWritten(t *testing.T) {
	cfg := settled(t)
	t.Setenv("ICEBATH_TEST_IMAGE", "registry.example/never-shown:1")
	t.Setenv("ICEBATH_TEST_DATA", "/srv/never-shown")
	t.Setenv("ICEBATH_TEST_NET", "never-shown-net")
	t.Setenv("ICEBATH_TEST_SHM", "2g")
	t.Setenv("ICEBATH_TEST_MEMORY", "4096")
	for key, value := range map[string]any{
		dockerconfig.Image:             "${ICEBATH_TEST_IMAGE}",
		dockerconfig.Volumes:           []any{"${ICEBATH_TEST_DATA}:/data", "/plain:/plain"},
		dockerconfig.ExtraArgs:         []any{"--network=${ICEBATH_TEST_NET}"},
		dockerconfig.ShmSize:           "${ICEBATH_TEST_SHM}",
		dockerconfig.Network:           false,
		terminalconfig.ContainerMemory: "${ICEBATH_TEST_MEMORY}",
	} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	o, err := readOptions(cfg, "default")
	if err != nil {
		t.Fatal(err)
	}
	// Container options use expanded values.
	if o.image != "registry.example/never-shown:1" || !slices.Equal(o.volumes, []string{"/srv/never-shown:/data", "/plain:/plain"}) ||
		o.memory != 4096 || o.shm != "2g" || !slices.Equal(o.extra, []string{"--network=never-shown-net"}) {
		t.Fatalf("unexpected container options: %+v", o)
	}
	// User-facing command output preserves variable references.
	c := &container{docker: engine{program: "/usr/bin/docker", shown: "/usr/bin/docker"}, o: o, image: o.image, shown: o.said.Say(o.image)}
	argv := []string{"/usr/bin/docker", "run", "-v", o.volumes[0], "-v", o.volumes[1], "--memory", "4096m", "--shm-size", o.shm, o.extra[0],
		o.image}
	want := "/usr/bin/docker run -v ${ICEBATH_TEST_DATA}:/data -v /plain:/plain --memory ${ICEBATH_TEST_MEMORY}m --shm-size " +
		"${ICEBATH_TEST_SHM} --network=${ICEBATH_TEST_NET} ${ICEBATH_TEST_IMAGE}"
	if told := strings.Join(c.told(argv), " "); told != want {
		t.Fatalf("unexpected formatted command: %s", told)
	}
	if got := listOf(o.said.All(o.volumes)); strings.Contains(got, "never-shown") || !strings.Contains(got, "${ICEBATH_TEST_DATA}:/data") {
		t.Fatalf("unexpected formatted volumes: %s", got)
	}
	// Disabling Network rejects --network flags using the raw setting expression.
	_, err = (&registrant{cgroups: map[string]probe{}, storage: map[string]probe{}}).resourceArgs(context.Background(), engine{},
		&options{extra: o.extra, said: o.said})
	if err == nil || !strings.Contains(err.Error(), `"${ICEBATH_TEST_NET}"`) || strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("unexpected network error: %v", err)
	}
	// Proxy conflicts also preserve raw flag expressions.
	proxy := egress{enforce: true, overrides: map[string]string{"HTTPS_PROXY": "http://host.docker.internal:1"}}
	if err := proxy.checkExtra(o.extra, o.said); err == nil || !strings.Contains(err.Error(), "--network=${ICEBATH_TEST_NET}") ||
		strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("unexpected proxy error: %v", err)
	}
	// Malformed list settings report the raw setting expression.
	_, own := cfg.Files()
	if err := os.WriteFile(own, []byte("terminal:\n  docker:\n    volumes: \"[${ICEBATH_TEST_DATA}\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := list(cfg, dockerconfig.Volumes, nil); err == nil || !strings.Contains(err.Error(), "[${ICEBATH_TEST_DATA}") ||
		strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("unexpected malformed list error: %v", err)
	}
}
