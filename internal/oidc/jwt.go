package oidc

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// jwk is one key of a JWKS document (RFC 7517), the fields this package
// reads.
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// key is a parsed public key with its id and, when the JWKS names one, its
// algorithm.
type key struct {
	kid string
	alg string
	pub crypto.PublicKey
}

// parseJWKS reads the signing keys of a JWKS document. Keys of other types,
// for encryption, or that do not parse are skipped.
func parseJWKS(data []byte) ([]key, error) {
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	var out []key
	for _, k := range doc.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, err := k.public()
		if err != nil {
			continue
		}
		out = append(out, key{kid: k.Kid, alg: k.Alg, pub: pub})
	}
	if len(out) == 0 {
		return nil, errors.New("jwks: no usable signing key")
	}
	return out, nil
}

func b64(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func (k jwk) public() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err := b64(k.N)
		if err != nil {
			return nil, err
		}
		e, err := b64(k.E)
		if err != nil || len(e) == 0 || len(e) > 4 {
			return nil, errors.New("bad exponent")
		}
		var exp int
		for _, c := range e {
			exp = exp<<8 | int(c)
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}
		if pub.N.BitLen() < 2048 {
			return nil, errors.New("RSA key shorter than 2048 bits")
		}
		return pub, nil
	case "EC":
		var curve elliptic.Curve
		var check ecdh.Curve
		switch k.Crv {
		case "P-256":
			curve, check = elliptic.P256(), ecdh.P256()
		case "P-384":
			curve, check = elliptic.P384(), ecdh.P384()
		case "P-521":
			curve, check = elliptic.P521(), ecdh.P521()
		default:
			return nil, errors.New("unknown curve")
		}
		x, err := b64(k.X)
		if err != nil {
			return nil, err
		}
		y, err := b64(k.Y)
		if err != nil {
			return nil, err
		}
		size := (curve.Params().BitSize + 7) / 8
		if len(x) != size || len(y) != size {
			return nil, errors.New("bad point size")
		}
		// crypto/ecdh checks that the point is on the curve.
		raw := append([]byte{4}, append(x, y...)...)
		if _, err := check.NewPublicKey(raw); err != nil {
			return nil, err
		}
		return &ecdsa.PublicKey{Curve: curve, X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}, nil
	case "OKP":
		if k.Crv != "Ed25519" {
			return nil, errors.New("unknown curve")
		}
		x, err := b64(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return nil, errors.New("bad Ed25519 key")
		}
		return ed25519.PublicKey(x), nil
	}
	return nil, errors.New("unknown key type")
}

// verifyJWS checks the signature of a compact JWS with one of keys and
// returns its payload. Only asymmetric algorithms are accepted: "none" and
// the HMAC ones never are, so a token cannot be signed with the client
// secret or not at all.
func verifyJWS(token string, keys []key) ([]byte, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a compact JWS")
	}
	hb, err := b64(parts[0])
	if err != nil {
		return nil, errors.New("bad header encoding")
	}
	var hdr struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Crit json.RawMessage `json:"crit"`
	}
	if err := json.Unmarshal(hb, &hdr); err != nil {
		return nil, errors.New("bad header")
	}
	if hdr.Crit != nil {
		return nil, errors.New("critical header extensions are not supported")
	}
	sig, err := b64(parts[2])
	if err != nil {
		return nil, errors.New("bad signature encoding")
	}
	signed := []byte(parts[0] + "." + parts[1])
	tried := false
	for _, k := range keys {
		if hdr.Kid != "" && k.kid != "" && k.kid != hdr.Kid {
			continue
		}
		if k.alg != "" && k.alg != hdr.Alg {
			continue
		}
		ok, applies := verifyWith(hdr.Alg, k.pub, signed, sig)
		if !applies {
			continue
		}
		tried = true
		if ok {
			payload, err := b64(parts[1])
			if err != nil {
				return nil, errors.New("bad payload encoding")
			}
			return payload, nil
		}
	}
	if !tried {
		return nil, errNoKey
	}
	return nil, errors.New("signature does not verify")
}

// errNoKey says that no key fits the token's kid and algorithm; the caller
// may fetch the JWKS again (the provider rotated its keys).
var errNoKey = errors.New("no key for the token's kid and alg")

// verifyWith checks one signature. applies is false when alg does not fit
// the key's type.
func verifyWith(alg string, pub crypto.PublicKey, signed, sig []byte) (ok, applies bool) {
	switch alg {
	case "RS256", "RS384", "RS512", "PS256", "PS384", "PS512":
		rk, isRSA := pub.(*rsa.PublicKey)
		if !isRSA {
			return false, false
		}
		h, digest := hashFor(alg[2:], signed)
		if alg[0] == 'R' {
			return rsa.VerifyPKCS1v15(rk, h, digest, sig) == nil, true
		}
		return rsa.VerifyPSS(rk, h, digest, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) == nil, true
	case "ES256", "ES384", "ES512":
		ek, isEC := pub.(*ecdsa.PublicKey)
		if !isEC {
			return false, false
		}
		want := map[string]int{"ES256": 256, "ES384": 384, "ES512": 521}[alg]
		if ek.Curve.Params().BitSize != want {
			return false, false
		}
		size := (want + 7) / 8
		if len(sig) != 2*size {
			return false, true
		}
		_, digest := hashFor(alg[2:], signed)
		r, s := new(big.Int).SetBytes(sig[:size]), new(big.Int).SetBytes(sig[size:])
		return ecdsa.Verify(ek, digest, r, s), true
	case "EdDSA", "Ed25519":
		ok, isEd := pub.(ed25519.PublicKey)
		if !isEd {
			return false, false
		}
		return ed25519.Verify(ok, signed, sig), true
	}
	return false, false
}

func hashFor(bits string, data []byte) (crypto.Hash, []byte) {
	switch bits {
	case "384":
		d := sha512.Sum384(data)
		return crypto.SHA384, d[:]
	case "512":
		d := sha512.Sum512(data)
		return crypto.SHA512, d[:]
	}
	d := sha256.Sum256(data)
	return crypto.SHA256, d[:]
}
