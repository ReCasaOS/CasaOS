package v1

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// The .ppk files in testdata/ppk were made by puttygen 0.83 (throwaway test keys), each with its .pub;
// those named -pass have the passphrase "correct horse".
const ppkPass = "correct horse"

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "ppk", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func fixturePub(t *testing.T, name string) ssh.PublicKey {
	t.Helper()
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(readFixture(t, name+".pub")))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

var ppkFixtures = []string{
	"ed25519-v3", "ed25519-v3-pass", "ed25519-v3-argon2i",
	"rsa-v3", "rsa-v3-pass",
	"ecdsa256-v3", "ecdsa256-v3-pass", "ecdsa384-v3-pass", "ecdsa521-v3",
}

// version 2 files: refused, whatever they hold
var ppkV2Fixtures = []string{"ed25519-v2", "ed25519-v2-pass", "rsa-v2", "rsa-v2-pass", "ecdsa256-v2", "ecdsa256-v2-pass"}

func passFor(name string) string {
	if strings.Contains(name, "pass") || strings.Contains(name, "argon2") {
		return ppkPass
	}
	return ""
}

func TestParsePPK(t *testing.T) {
	for _, name := range ppkFixtures {
		t.Run(name, func(t *testing.T) {
			signer, err := parsePPK([]byte(readFixture(t, name+".ppk")), []byte(passFor(name)))
			if err != nil {
				t.Fatal(err)
			}
			pub := fixturePub(t, name)
			if !bytes.Equal(signer.PublicKey().Marshal(), pub.Marshal()) {
				t.Fatal("not the key of the .pub")
			}
			sig, err := signer.Sign(rand.Reader, []byte("data"))
			if err != nil {
				t.Fatal(err)
			}
			if err := pub.Verify([]byte("data"), sig); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestParsePPKErrors(t *testing.T) {
	var missing *ssh.PassphraseMissingError
	if _, err := parsePPK([]byte(readFixture(t, "rsa-v3-pass.ppk")), nil); !errors.As(err, &missing) {
		t.Fatalf("no passphrase: %v", err)
	}
	for _, name := range []string{"ed25519-v3-pass", "rsa-v3-pass"} {
		if _, err := parsePPK([]byte(readFixture(t, name+".ppk")), []byte("nope")); !errors.Is(err, x509.IncorrectPasswordError) {
			t.Fatalf("%s wrong passphrase: %v", name, err)
		}
	}
	// version 2, with or without its passphrase: refused before any passphrase is asked
	for _, name := range ppkV2Fixtures {
		for _, pass := range []string{"", ppkPass} {
			if _, err := parsePPK([]byte(readFixture(t, name+".ppk")), []byte(pass)); !errors.Is(err, errPPKv2) {
				t.Fatalf("%s %q: %v", name, pass, err)
			}
		}
	}
	// a passphrase given for a key that has none: the key alone is enough
	if _, err := parsePPK([]byte(readFixture(t, "ed25519-v3.ppk")), []byte("pp")); err != nil {
		t.Fatal(err)
	}
	// Argon2d: x/crypto has no Argon2d
	if _, err := parsePPK([]byte(readFixture(t, "ed25519-v3-argon2d.ppk")), []byte(ppkPass)); err == nil || errors.Is(err, x509.IncorrectPasswordError) || errors.As(err, &missing) {
		t.Fatalf("argon2d: %v", err)
	}
	// a cost the box cannot afford is refused before Argon2 runs
	huge := strings.Replace(readFixture(t, "ed25519-v3-pass.ppk"), "Argon2-Memory: 8192", "Argon2-Memory: 4294967295", 1)
	if _, err := parsePPK([]byte(huge), []byte(ppkPass)); err == nil || errors.Is(err, x509.IncorrectPasswordError) {
		t.Fatalf("huge memory: %v", err)
	}
}

// A tampered or cut file never panics and is never accepted.
func TestParsePPKTamperedOrTruncated(t *testing.T) {
	// not a v3 file with a passphrase: Argon2 at each byte is too slow
	for _, name := range []string{"ed25519-v3", "rsa-v3", "ecdsa256-v3", "ed25519-v2"} {
		file := readFixture(t, name+".ppk")
		pass := []byte(passFor(name))
		for i := 0; i < len(file); i++ {
			// only the last line end cut: still the whole file
			if _, err := parsePPK([]byte(file[:i]), pass); err == nil && strings.TrimSpace(file[:i]) != strings.TrimSpace(file) {
				t.Fatalf("%s cut at %d accepted", name, i)
			}
			flipped := []byte(file)
			flipped[i] ^= 0x01
			if signer, err := parsePPK(flipped, pass); err == nil && !bytes.Equal(signer.PublicKey().Marshal(), fixturePub(t, name).Marshal()) {
				t.Fatalf("%s flipped at %d gave another key", name, i)
			}
		}
	}
}

// A change to a field the MAC covers is refused, also when the file is not encrypted.
func TestParsePPKAuthenticatedFields(t *testing.T) {
	for _, name := range []string{"ed25519-v3", "rsa-v3", "ed25519-v3-pass"} {
		file := readFixture(t, name+".ppk")
		changed := strings.Replace(file, "Comment: "+name, "Comment: "+name+"x", 1)
		if changed == file {
			t.Fatalf("%s: no comment to change", name)
		}
		if _, err := parsePPK([]byte(changed), []byte(passFor(name))); err == nil {
			t.Fatalf("%s: a changed comment was accepted", name)
		}
	}
}

// A file cut after its Argon2 parameters is refused before any derivation.
func TestParsePPKNoDerivationForACutFile(t *testing.T) {
	file := readFixture(t, "ed25519-v3-pass.ppk")
	cut := file[:strings.Index(file, "Private-Lines")]
	ppkDerivations <- struct{}{} // a derivation would wait here
	defer func() { <-ppkDerivations }()
	done := make(chan error, 1)
	go func() {
		_, err := parsePPK([]byte(cut), []byte(ppkPass))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a derivation was started for a cut file")
	}
}

// Through the login route: a .ppk logs in, and each failure gives the reason the dashboard acts on.
func TestSshLoginWithPPK(t *testing.T) {
	var pubs []ssh.PublicKey
	for _, name := range ppkFixtures {
		pubs = append(pubs, fixturePub(t, name))
	}
	box := newTestBox(t, pubs...)
	login := func(key, pass string) (int, string) {
		code, res := postLogin(t, map[string]string{"username": "ubuntu", "port": box.port, "private_key": key, "passphrase": pass})
		return code, reasonOf(res)
	}
	for _, name := range ppkFixtures {
		key := readFixture(t, name+".ppk")
		if code, reason := login(key, passFor(name)); code != 200 {
			t.Fatalf("%s: %d %s", name, code, reason)
		}
		// as a Windows browser reads the file
		if code, reason := login(strings.ReplaceAll(key, "\n", "\r\n"), passFor(name)); code != 200 {
			t.Fatalf("%s CRLF: %d %s", name, code, reason)
		}
	}
	clearKey := readFixture(t, "ed25519-v3.ppk")
	tampered := strings.Replace(clearKey, "Private-MAC: ", "Private-MAC: 00", 1)
	tampered = tampered[:strings.LastIndex(tampered, "\n")-2] + "\n"
	cases := []struct {
		name, key, pass, reason string
	}{
		{"passphrase missing", readFixture(t, "ed25519-v3-pass.ppk"), "", "passphrase_needed"},
		{"wrong passphrase v3", readFixture(t, "ed25519-v3-pass.ppk"), "nope", "wrong_passphrase"},
		{"wrong passphrase RSA", readFixture(t, "rsa-v3-pass.ppk"), "nope", "wrong_passphrase"},
		{"version 2", readFixture(t, "ed25519-v2.ppk"), "", "ppk_v2_unsupported"},
		{"version 2, encrypted, no passphrase", readFixture(t, "rsa-v2-pass.ppk"), "", "ppk_v2_unsupported"},
		{"version 2, encrypted, its passphrase", readFixture(t, "ecdsa256-v2-pass.ppk"), ppkPass, "ppk_v2_unsupported"},
		{"bad MAC", tampered, "", "key_unreadable"},
		{"truncated", clearKey[:len(clearKey)/2], "", "key_unreadable"},
		{"argon2d", readFixture(t, "ed25519-v3-argon2d.ppk"), ppkPass, "key_unreadable"},
	}
	for _, c := range cases {
		if code, reason := login(c.key, c.pass); code != 400 || reason != c.reason {
			t.Fatalf("%s: %d %q, want %q", c.name, code, reason, c.reason)
		}
	}
}
