package monitoring

import "testing"

func TestShownStripsCredentialsAndQueries(t *testing.T) {
	for _, c := range []struct {
		raw, want string
	}{
		{"user:pass@collector:4317", "collector:4317"},
		{"collector:4317?k=v", "collector:4317"},
		{"dns:///collector:4317", "dns:///collector:4317"},
		{"https://user:pa/ss@collector/v1", "https://collector/v1"},
		{"https://user:pass@[2001:db8::1]:4318/v1/traces?token=secret#frag", "https://[2001:db8::1]:4318/v1/traces"},
		{"user:pass@[::1]:4317", "[::1]:4317"},
	} {
		if got := Shown(c.raw); got != c.want {
			t.Errorf("Shown(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}
