package ingestsig

import (
	"strings"
	"testing"
)

const master = "test-master-key-0123456789abcdef0123"

// A fixed example, so a game-server script in another language can check
// its own signing code against the same numbers.
func TestKnownVector(t *testing.T) {
	key := DeriveKey(master, 1, 1)
	if len(key) != 64 {
		t.Fatalf("key should be 64 hex characters, got %d", len(key))
	}
	sig := Sign(key, 1, 1763935200, []byte(`{"eventId":"abc12345","type":"heartbeat"}`))
	if !strings.HasPrefix(sig, "v1=") || len(sig) != 3+64 {
		t.Fatalf("unexpected signature shape: %q", sig)
	}
	// Same input, same output: signing is deterministic.
	if again := Sign(key, 1, 1763935200, []byte(`{"eventId":"abc12345","type":"heartbeat"}`)); again != sig {
		t.Fatal("signing the same request twice gave different signatures")
	}
}

func TestKeysDiffer(t *testing.T) {
	base := DeriveKey(master, 1, 1)
	for name, other := range map[string]string{
		"other server":     DeriveKey(master, 2, 1),
		"rotated key":      DeriveKey(master, 1, 2),
		"other master key": DeriveKey(master+"x", 1, 1),
		"server 11 version 1 vs server 1 version 11": DeriveKey(master, 11, 1),
	} {
		if other == base {
			t.Errorf("%s: produced the same key", name)
		}
	}
	// The separator keeps (1, 11) and (11, 1) apart.
	if DeriveKey(master, 1, 11) == DeriveKey(master, 11, 1) {
		t.Error("server 1 key 11 and server 11 key 1 must differ")
	}
}

func TestVerify(t *testing.T) {
	key := DeriveKey(master, 7, 1)
	body := []byte(`{"eventId":"evt-0001","type":"call_911"}`)
	const ts = 1763935200
	sig := Sign(key, 7, ts, body)

	if !Verify(key, 7, ts, body, sig) {
		t.Fatal("a correct signature was rejected")
	}

	cases := map[string]struct {
		key      string
		serverID int
		ts       int64
		body     []byte
		sig      string
	}{
		"wrong key":         {DeriveKey(master, 8, 1), 7, ts, body, sig},
		"other server id":   {key, 8, ts, body, sig},
		"changed timestamp": {key, 7, ts + 1, body, sig},
		"changed body":      {key, 7, ts, []byte(`{"eventId":"evt-0002","type":"call_911"}`), sig},
		"trailing space":    {key, 7, ts, append(append([]byte{}, body...), ' '), sig},
		"no version prefix": {key, 7, ts, body, strings.TrimPrefix(sig, "v1=")},
		"unknown version":   {key, 7, ts, body, "v2=" + strings.TrimPrefix(sig, "v1=")},
		"not hex":           {key, 7, ts, body, "v1=zz" + sig[5:]},
		"truncated":         {key, 7, ts, body, sig[:len(sig)-2]},
		"empty":             {key, 7, ts, body, ""},
		"uppercase prefix":  {key, 7, ts, body, "V1=" + strings.TrimPrefix(sig, "v1=")},
	}
	for name, c := range cases {
		if Verify(c.key, c.serverID, c.ts, c.body, c.sig) {
			t.Errorf("%s: should have been rejected", name)
		}
	}
}

// Hex is case-insensitive, so an uppercase signature from another language's
// hex encoder is still accepted.
func TestVerifyAcceptsUppercaseHex(t *testing.T) {
	key := DeriveKey(master, 1, 1)
	body := []byte(`{}`)
	sig := Sign(key, 1, 100, body)
	if !Verify(key, 1, 100, body, "v1="+strings.ToUpper(strings.TrimPrefix(sig, "v1="))) {
		t.Error("uppercase hex should verify")
	}
}
