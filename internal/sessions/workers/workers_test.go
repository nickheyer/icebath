package workers_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// hexSuffix matches 16 lowercase hex digits at the end of an id
var hexSuffix = regexp.MustCompile(`^[0-9a-f]{16}$`)

// TestExecutionIDShapes checks the three execution id shapes and the reads over them: the admission prefix, a turn id with its session
// and 16 random hex digits, a child id under its parent with its depth, and the descendant range, which holds children at every depth and
// nothing else.
func TestExecutionIDShapes(t *testing.T) {
	if got := workers.AdmissionExecution("adm-1"); got != "admission-worker:adm-1" || !strings.HasPrefix(got, workers.AdmissionPrefix) {
		t.Errorf("AdmissionExecution = %q, want admission-worker:adm-1", got)
	}

	turn := workers.TurnExecution("sess-1")
	if suffix, ok := strings.CutPrefix(turn, "turn:sess-1:"); !ok || !hexSuffix.MatchString(suffix) || !strings.HasPrefix(turn,
		workers.TurnPrefix) {
		t.Errorf("TurnExecution = %q, want turn:sess-1: and 16 hex digits", turn)
	}
	if again := workers.TurnExecution("sess-1"); again == turn {
		t.Errorf("TurnExecution gave %q twice", turn)
	}

	child := workers.ChildExecution("root")
	if suffix, ok := strings.CutPrefix(child, "root/child:"); !ok || !hexSuffix.MatchString(suffix) {
		t.Errorf("ChildExecution = %q, want root/child: and 16 hex digits", child)
	}
	grandchild := workers.ChildExecution(child)
	for id, depth := range map[string]int{"root": 0, child: 1, grandchild: 2, "admission-worker:a": 0} {
		if got := workers.Depth(id); got != depth {
			t.Errorf("Depth(%q) = %d, want %d", id, got, depth)
		}
	}

	low, high := workers.Descendants("root")
	if low != "root/child:" || high != "root/child;" {
		t.Errorf("Descendants = %q, %q, want root/child:, root/child;", low, high)
	}
	inside := func(id string) bool { return id >= low && id < high }
	for _, id := range []string{child, grandchild, "root/child:x/child:y"} {
		if !inside(id) {
			t.Errorf("%q is a descendant of root, but outside the range", id)
		}
	}
	for _, id := range []string{"root", "root/childx", "root/child;", "root2/child:a", "roo/child:a", "root/unit:d/child:a"} {
		if inside(id) {
			t.Errorf("%q is no descendant of root, but inside the range", id)
		}
	}
}

// TestSecretDigestAndProof checks the digest an execution row keeps of its secret, the identity bound on the secret, and the proof
// check, which matches only the secret the digest was made from.
func TestSecretDigestAndProof(t *testing.T) {
	sum := sha256.Sum256([]byte("secret-of-the-run"))
	digest, err := workers.SecretDigest("secret-of-the-run")
	if err != nil || digest != hex.EncodeToString(sum[:]) {
		t.Errorf("SecretDigest = %q, %v, want %x", digest, err, sum)
	}
	if _, err := workers.SecretDigest(strings.Repeat("é", 1024)); err != nil {
		t.Errorf("a secret of 1024 characters: SecretDigest = %v, want nil", err)
	}
	for _, secret := range []string{"", strings.Repeat("x", 1025), "\xff\xfe"} {
		if _, err := workers.SecretDigest(secret); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "adoption_secret", "")) {
			t.Errorf("SecretDigest(%q) = %v, want invalid_params for adoption_secret", secret, err)
		}
	}

	for _, c := range []struct {
		digest, secret string
		want           bool
	}{
		{digest, "secret-of-the-run", true},
		{digest, "secret-of-another-run", false},
		{digest[:10], "secret-of-the-run", false},
		{"", "secret-of-the-run", false},
	} {
		if got, err := workers.Proves(c.digest, c.secret); err != nil || got != c.want {
			t.Errorf("Proves(%q, %q) = %v, %v, want %v", c.digest, c.secret, got, err, c.want)
		}
	}
	if _, err := workers.Proves(digest, ""); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "adoption_secret", "")) {
		t.Errorf("Proves with an empty secret = %v, want invalid_params for adoption_secret", err)
	}
}

// TestNewSecret checks that a new secret is 64 lowercase hex digits, new on every call, and fits both the identity bound and the bounds
// of a child.reserve secret.
func TestNewSecret(t *testing.T) {
	secret := workers.NewSecret()
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(secret) {
		t.Errorf("NewSecret = %q, want 64 hex digits", secret)
	}
	if workers.NewSecret() == secret {
		t.Error("NewSecret gave the same secret twice")
	}
	if _, err := workers.SecretDigest(secret); err != nil {
		t.Errorf("SecretDigest of a new secret = %v, want nil", err)
	}
	if len(secret) < workers.ChildSecretMin || len(secret) > workers.ChildSecretMax {
		t.Errorf("a new secret has %d characters, outside %d to %d", len(secret), workers.ChildSecretMin, workers.ChildSecretMax)
	}
}
