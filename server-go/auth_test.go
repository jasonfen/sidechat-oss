package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"testing"
)

// Hashes made by Bun 1.x: Bun.password.hash(pw, { algorithm: "bcrypt", cost: 4 }).
func TestBunPasswordOK(t *testing.T) {
	cases := []struct{ pw, hash string }{
		{strings.Repeat("a", 50), "$2b$04$m0UUVC1viivAD1KUFXDixO6Bjm/tPtQVaZBd8vE5k7WRlygfCmiBO"},
		{strings.Repeat("x", 100), "$2b$04$QI2HUlrsTTNHK0d1x1NL5e8RgfzrfNlwQNiaXxYoCcArN.Dpq/bpG"},
		// Same first 72 bytes as above but a different tail: only the SHA-512 prehash tells them apart.
		{strings.Repeat("x", 72) + strings.Repeat("DIFFERENT", 3), "$2b$04$2MpjXzlYD9fG7TzatwTZH.WoSrgr0gpFlUp7.Iw.6ABUfNlEUBFWm"},
		{"héllo-wörld-ünïcode", "$2b$04$LnVaLRjdiU.GtMGURQ2qROzjYD5mxn/jjtkD0sRYKYWAUFihUW1Pm"},
		// 40 characters, 80 bytes: the 72 limit is in bytes.
		{strings.Repeat("é", 40), "$2b$04$8cQiup00Dwddv6vAo7JJl.9yB8DLeYHY.uMBxS2YFQuVVoVnqSpt2"},
	}
	for _, c := range cases {
		if ok, err := bunPasswordOK(c.hash, c.pw); !ok || err != nil {
			t.Errorf("len %d: want ok, got %v %v", len(c.pw), ok, err)
		}
		if ok, _ := bunPasswordOK(c.hash, c.pw+"!"); ok {
			t.Errorf("len %d: wrong password accepted", len(c.pw))
		}
	}
	if ok, _ := bunPasswordOK(cases[1].hash, cases[2].pw); ok {
		t.Error("long passwords sharing 72 bytes must not match")
	}
	if ok, err := bunPasswordOK(cases[0].hash, ""); ok || err != nil {
		t.Error("empty password: want false, nil")
	}
	if _, err := bunPasswordOK("x", "pw"); err == nil {
		t.Error("non-bcrypt hash: want an error (Bun throws)")
	}

	// Our own hashes round-trip, long ones included, labelled $2b$ like Bun's.
	for _, pw := range []string{"short-pw", strings.Repeat("z", 90)} {
		h, err := bunPasswordHash(pw, 4)
		if err != nil || !strings.HasPrefix(h, "$2b$04$") {
			t.Fatalf("hash %q: %v", h, err)
		}
		if ok, _ := bunPasswordOK(h, pw); !ok {
			t.Errorf("round trip failed for len %d", len(pw))
		}
	}
}

// A key and signatures made by ssh-keygen (-t ed25519; -Y sign -n <ns>) over sigNonce.
const (
	sigPub   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOpzMTTi75VuK9L0kUfGXElTAFS23z4ZTQzn0x2bMPFX fixture"
	sigNonce = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	sigOK    = "U1NIU0lHAAAAAQAAADMAAAALc3NoLWVkMjU1MTkAAAAg6nMxNOLvlW4r0vSRR8ZcSVMAVLbfPhlNDOfTHZsw8VcAAAAIc2lkZWNoYXQAAAAAAAAABnNoYTUxMgAAAFMAAAALc3NoLWVkMjU1MTkAAABAy3hyPEgvl3nPzeV1Vj6P7/EIVuyEQdMTyByCq7SIZiGaZoWexY8c+HsoDzbROaqtSs8m/g3mIdr7CH6FNMQPAA=="
	sigGit   = "U1NIU0lHAAAAAQAAADMAAAALc3NoLWVkMjU1MTkAAAAg6nMxNOLvlW4r0vSRR8ZcSVMAVLbfPhlNDOfTHZsw8VcAAAADZ2l0AAAAAAAAAAZzaGE1MTIAAABTAAAAC3NzaC1lZDI1NTE5AAAAQB4/ofx8yj9u95GRET4xADmpITGa7XAvKvnx0JlfldzIuXjOu4FWHvN43399xdEs9tXQOttQOLMTwVJszX38WQc="
)

func TestVerifySignature(t *testing.T) {
	if !verifySignature(sigPub, sigNonce, sigOK) {
		t.Error("ssh-keygen SSHSIG (namespace sidechat) rejected")
	}
	if verifySignature(sigPub, sigNonce, sigGit) {
		t.Error("namespace git accepted")
	}
	if verifySignature(sigPub, strings.Replace(sigNonce, "0", "1", 1), sigOK) {
		t.Error("signature accepted for another nonce")
	}
	if verifySignature(sigPub, sigNonce, sigOK[:len(sigOK)-20]) || verifySignature(sigPub, sigNonce, "not base64 at all") {
		t.Error("truncated or garbage signature accepted")
	}

	// Raw Ed25519 over the nonce bytes, as WebCrypto clients send.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	line := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(append(sshStr([]byte("ssh-ed25519")), sshStr(pub)...)) + " raw"
	raw := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(sigNonce)))
	if !verifySignature(line, sigNonce, raw) {
		t.Error("raw Ed25519 signature rejected")
	}
	if verifySignature(sigPub, sigNonce, raw) {
		t.Error("raw signature accepted for another key")
	}

	fp, err := computeFingerprint(sigPub)
	if err != nil || len(fp) != 64 {
		t.Errorf("fingerprint %q %v", fp, err)
	}
	for _, bad := range []string{"ssh-rsa AAAA x", "ssh-ed25519", "ssh-ed25519 AAAA x", ""} {
		if _, err := computeFingerprint(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func sshStr(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}
