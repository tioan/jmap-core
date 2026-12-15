package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
)

func enc(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func jws(t *testing.T, alg string, sign func([]byte) []byte) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": alg})
	s := enc(h) + "." + enc([]byte(`{"sub":"x"}`))
	return s + "." + enc(sign([]byte(s)))
}

func TestES256AndEdDSA(t *testing.T) {
	ek, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecJWK, _ := json.Marshal(map[string]any{"keys": []any{map[string]string{"kty": "EC", "crv": "P-256", "x": enc(ek.X.FillBytes(make([]byte, 32))), "y": enc(ek.Y.FillBytes(make([]byte, 32)))}}})
	keys, err := parseJWKS(ecJWK)
	if err != nil {
		t.Fatal(err)
	}
	tok := jws(t, "ES256", func(b []byte) []byte {
		d := sha256.Sum256(b)
		r, s, _ := ecdsa.Sign(rand.Reader, ek, d[:])
		return append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	})
	if _, err := verifyJWS(tok, keys); err != nil {
		t.Errorf("ES256: %v", err)
	}
	// The same token claimed as RS256 finds no key.
	if _, err := verifyJWS(strings.Replace(tok, enc([]byte(`{"alg":"ES256"}`)), enc([]byte(`{"alg":"RS256"}`)), 1), keys); err == nil {
		t.Error("alg confusion passed")
	}

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	edJWK, _ := json.Marshal(map[string]any{"keys": []any{map[string]string{"kty": "OKP", "crv": "Ed25519", "x": enc(pub)}}})
	keys, err = parseJWKS(edJWK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyJWS(jws(t, "EdDSA", func(b []byte) []byte { return ed25519.Sign(priv, b) }), keys); err != nil {
		t.Errorf("EdDSA: %v", err)
	}
}

func TestJWKSRefusesWeakAndOffCurveKeys(t *testing.T) {
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	doc, _ := json.Marshal(map[string]any{"keys": []any{
		map[string]string{"kty": "RSA", "n": enc(small.N.Bytes()), "e": enc(big.NewInt(int64(small.E)).Bytes())},
		map[string]string{"kty": "EC", "crv": "P-256", "x": enc(make([]byte, 32)), "y": enc(make([]byte, 32))},
		map[string]string{"kty": "oct", "k": "c2VjcmV0"},
	}})
	if _, err := parseJWKS(doc); err == nil {
		t.Error("weak or invalid keys accepted")
	}
}

func TestRS256PSS(t *testing.T) {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	doc, _ := json.Marshal(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "n": enc(k.N.Bytes()), "e": enc(big.NewInt(int64(k.E)).Bytes())}}})
	keys, _ := parseJWKS(doc)
	tok := jws(t, "PS256", func(b []byte) []byte {
		d := sha256.Sum256(b)
		s, _ := rsa.SignPSS(rand.Reader, k, crypto.SHA256, d[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		return s
	})
	if _, err := verifyJWS(tok, keys); err != nil {
		t.Error(err)
	}
}
