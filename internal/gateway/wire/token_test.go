package wire

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSignedTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
	}))
	defer server.Close()
	keys := &Keys{URL: server.URL}
	now := time.Now()
	token, err := Sign(Claims{"iss": "service", "aud": []string{"app", "other"}, "exp": now.Add(time.Hour).Unix()}, key, "k1")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := keys.Verify(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Text("iss") != "service" || !claims.For("app") || claims.For("nobody") {
		t.Errorf("the token says %v", claims)
	}
	if _, err := keys.Verify(context.Background(), token); err != nil || asked != 1 {
		t.Errorf("a second check gave %v after the keys were read %d times, want them read once", err, asked)
	}
	// A token changed after it was signed, one that ran out, and one signed by someone else are all refused
	parts := strings.Split(token, ".")
	forged, _ := json.Marshal(Claims{"iss": "someone", "exp": now.Add(time.Hour).Unix()})
	if _, err := keys.Verify(context.Background(), parts[0]+"."+base64.RawURLEncoding.EncodeToString(forged)+"."+parts[2]); err == nil {
		t.Error("a token changed after it was signed was taken")
	}
	old, _ := Sign(Claims{"exp": now.Add(-time.Hour).Unix()}, key, "k1")
	if _, err := keys.Verify(context.Background(), old); err == nil {
		t.Error("a token that ran out was taken")
	}
	stranger, _ := rsa.GenerateKey(rand.Reader, 2048)
	theirs, _ := Sign(Claims{"exp": now.Add(time.Hour).Unix()}, stranger, "k1")
	if _, err := keys.Verify(context.Background(), theirs); err == nil {
		t.Error("a token signed with a key of someone else was taken")
	}
	unknown, _ := Sign(Claims{"exp": now.Add(time.Hour).Unix()}, key, "k2")
	if _, err := keys.Verify(context.Background(), unknown); err == nil {
		t.Error("a token signed with a key the service does not publish was taken")
	}
	unsigned := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + parts[1] + "."
	if _, err := keys.Verify(context.Background(), unsigned); err == nil {
		t.Error("a token nobody signed was taken")
	}
}

func TestTokenIsKeptUntilItRunsOut(t *testing.T) {
	fetched := 0
	token := &Token{Fetch: func(context.Context) (string, time.Duration, error) {
		fetched++
		return "t" + string(rune('0'+fetched)), time.Hour, nil
	}}
	first, _ := token.Get(context.Background())
	second, _ := token.Get(context.Background())
	if first != "t1" || second != "t1" || fetched != 1 {
		t.Errorf("the token was fetched %d times and read %s then %s", fetched, first, second)
	}
	token.Drop()
	if third, _ := token.Get(context.Background()); third != "t2" {
		t.Errorf("a token asked for after the last was dropped is %s", third)
	}
	short := &Token{Fetch: func(context.Context) (string, time.Duration, error) {
		fetched++
		return "s", 0, nil
	}}
	short.Get(context.Background())
	before := fetched
	short.Get(context.Background())
	if fetched != before+1 {
		t.Error("a token that is good for no time was kept")
	}
}
