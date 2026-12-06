package tests

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"ks-intercom-gateway/src/gateway"
)

// Computed with Python's hmac/hashlib/base64 from the algorithm in auth.dart:
// key "vector-key", call "call-x", valid until the year 2100.
const vectorToken = "eyJpbnRlcmNvbSI6ImNhbGwteCIsImZyb20iOiJraW9zayIsIm4iOiJhYjEyIiwiZXhwIjo0MTAyNDQ0ODAwMDAwfQ==." +
	"uSE5LYLVzTFgYrms0yXNERxKaYOs3cVH6W6aWYWOTnQ="

// vectorNow is half a minute before the reference token expires.
func vectorNow() time.Time { return time.UnixMilli(4102444800000).Add(-30 * time.Second) }

func TestGatewayAcceptsReferenceToken(t *testing.T) {
	var v gateway.Verifier
	v.SetClock(vectorNow)
	if !v.Verify("vector-key", vectorToken, "call-x") {
		t.Fatal("reference token refused")
	}
	if v.Verify("vector-key", vectorToken, "call-x") {
		t.Fatal("replayed token accepted")
	}
	var w gateway.Verifier
	w.SetClock(vectorNow)
	if w.Verify("other-key", vectorToken, "call-x") || w.Verify("vector-key", vectorToken, "call-y") {
		t.Fatal("token accepted for the wrong key or call")
	}
	// Today the reference token expires far ahead, which no token may.
	var x gateway.Verifier
	if x.Verify("vector-key", vectorToken, "call-x") {
		t.Fatal("a token good for decades accepted")
	}
}

// A token may expire at most a minute and some clock skew ahead.
func TestTokenExpiryIsLimited(t *testing.T) {
	token := func(exp time.Time) string {
		b, _ := json.Marshal(map[string]any{"intercom": "c", "from": "k", "n": "ab12", "exp": exp.UnixMilli()})
		p := base64.URLEncoding.EncodeToString(b)
		return p + "." + sign("k", p)
	}
	var v gateway.Verifier
	if !v.Verify("k", token(time.Now().Add(4*time.Minute)), "c") {
		t.Fatal("a token from a device whose clock runs some minutes ahead refused")
	}
	if v.Verify("k", token(time.Now().Add(time.Hour)), "c") {
		t.Fatal("a token good for an hour accepted")
	}
	if v.Verify("k", token(time.Now().Add(-time.Second)), "c") {
		t.Fatal("an expired token accepted")
	}
}

func TestTokensInterworkBothWays(t *testing.T) {
	var chk tokenChecker
	if !chk.ok("k", gateway.IssueToken("k", "c1", "gw"), "c1") {
		t.Fatal("a token issued by the gateway fails an independent check")
	}
	var v gateway.Verifier
	if !v.Verify("k", makeToken("k", "c2", "kiosk"), "c2") {
		t.Fatal("an independently built token fails the gateway's check")
	}
	if v.Verify("k", "", "c2") || v.Verify("", makeToken("k", "c3", "kiosk"), "c3") {
		t.Fatal("empty token or key accepted")
	}
}

func TestKeyFingerprint(t *testing.T) {
	if got := gateway.KeyFingerprint("abc"); got != "ba7816bf" { // sha256("abc") = ba7816bf...
		t.Fatalf("got %s", got)
	}
	if gateway.KeyFingerprint("some key") != fingerprint("some key") || gateway.KeyFingerprint("") != "" {
		t.Fatal("fingerprint mismatch")
	}
}
