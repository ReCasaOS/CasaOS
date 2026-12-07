package v1

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // PPK v2 is defined with SHA-1
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"math/big"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/ssh"
)

const ppkPrefix = "PuTTY-User-Key-File-"

var errPPKUnreadable = errors.New("ssh: not a PuTTY private key that can be read")

// the most a .ppk may ask of Argon2: the file comes from the browser
const (
	ppkMaxArgonMemoryKiB = 256 << 10
	ppkMaxArgonPasses    = 1000
	ppkMaxArgonLanes     = 16
)

// parsePPK reads a PuTTY private key file, version 2 or 3, as PuTTY's manual describes it
// (appendix "PPK file format"). Its errors are those of ssh.ParsePrivateKey, so a .ppk gets the
// same reasons as an OpenSSH key: PassphraseMissingError, x509.IncorrectPasswordError, or another.
func parsePPK(file, passphrase []byte) (ssh.Signer, error) {
	lines := strings.Split(strings.ReplaceAll(string(file), "\r", ""), "\n")
	i := 0
	field := func(name string) (string, bool) {
		if i >= len(lines) {
			return "", false
		}
		k, v, ok := strings.Cut(lines[i], ": ")
		if !ok || k != name {
			return "", false
		}
		i++
		return v, true
	}
	block := func(name string) ([]byte, bool) {
		v, ok := field(name)
		n, err := strconv.Atoi(v)
		if !ok || err != nil || n < 1 || n > 1024 || i+n > len(lines) {
			return nil, false
		}
		b, err := base64.StdEncoding.DecodeString(strings.Join(lines[i:i+n], ""))
		i += n
		return b, err == nil
	}

	if !strings.HasPrefix(lines[0], ppkPrefix) {
		return nil, errPPKUnreadable
	}
	version, alg, _ := strings.Cut(strings.TrimPrefix(lines[0], ppkPrefix), ": ")
	i = 1
	enc, ok1 := field("Encryption")
	comment, ok2 := field("Comment")
	pub, ok3 := block("Public-Lines")
	if !ok1 || !ok2 || !ok3 || (version != "2" && version != "3") || (enc != "none" && enc != "aes256-cbc") {
		return nil, errPPKUnreadable
	}
	encrypted := enc != "none"
	if !encrypted {
		passphrase = nil // a passphrase given for a key that has none: the key alone is enough
	} else if len(passphrase) == 0 {
		return nil, &ssh.PassphraseMissingError{}
	}

	var cipherKey, iv, macKey []byte
	var newMAC func() hash.Hash
	if version == "2" {
		newMAC = sha1.New
		if encrypted {
			a := sha1.Sum(append([]byte{0, 0, 0, 0}, passphrase...))
			b := sha1.Sum(append([]byte{0, 0, 0, 1}, passphrase...))
			cipherKey, iv = append(a[:], b[:12]...), make([]byte, aes.BlockSize)
		}
		m := sha1.Sum(append([]byte("putty-private-key-file-mac-key"), passphrase...))
		macKey = m[:]
	} else {
		newMAC = sha256.New
		if encrypted {
			kdf, ok := field("Key-Derivation")
			memory, ok1 := fieldUint(field("Argon2-Memory"))
			passes, ok2 := fieldUint(field("Argon2-Passes"))
			lanes, ok3 := fieldUint(field("Argon2-Parallelism"))
			saltHex, ok4 := field("Argon2-Salt")
			salt, err := hex.DecodeString(saltHex)
			if !ok || !ok1 || !ok2 || !ok3 || !ok4 || err != nil ||
				memory > ppkMaxArgonMemoryKiB || passes < 1 || passes > ppkMaxArgonPasses || lanes < 1 || lanes > ppkMaxArgonLanes {
				return nil, errPPKUnreadable
			}
			var out []byte
			switch kdf {
			case "Argon2id":
				out = argon2.IDKey(passphrase, salt, uint32(passes), uint32(memory), uint8(lanes), 80)
			case "Argon2i":
				out = argon2.Key(passphrase, salt, uint32(passes), uint32(memory), uint8(lanes), 80)
			default:
				// shortcut: x/crypto has no Argon2d, which puttygen uses only when asked; add it if someone needs it
				return nil, errPPKUnreadable
			}
			cipherKey, iv, macKey = out[:32], out[32:48], out[48:]
		}
	}

	priv, ok := block("Private-Lines")
	macHex, ok2 := field("Private-MAC")
	mac, err := hex.DecodeString(macHex)
	if !ok || !ok2 || err != nil {
		return nil, errPPKUnreadable
	}
	if encrypted {
		if len(priv)%aes.BlockSize != 0 {
			return nil, errPPKUnreadable
		}
		block, _ := aes.NewCipher(cipherKey)
		cipher.NewCBCDecrypter(block, iv).CryptBlocks(priv, priv)
	}
	h := hmac.New(newMAC, macKey)
	h.Write(ssh.Marshal(struct {
		Alg, Enc, Comment string
		Pub, Priv         []byte
	}{alg, enc, comment, pub, priv}))
	if !hmac.Equal(h.Sum(nil), mac) {
		if encrypted {
			return nil, x509.IncorrectPasswordError
		}
		return nil, errPPKUnreadable
	}

	key, err := ppkPrivateKey(alg, pub, priv)
	if err != nil {
		return nil, errPPKUnreadable
	}
	signer, err := ssh.NewSignerFromKey(key)
	// the private half must be that of the public key the file shows
	if err != nil || !bytes.Equal(signer.PublicKey().Marshal(), pub) {
		return nil, errPPKUnreadable
	}
	return signer, nil
}

func fieldUint(v string, ok bool) (uint64, bool) {
	n, err := strconv.ParseUint(v, 10, 32)
	return n, ok && err == nil
}

// ppkPrivateKey makes the key from the public and private blobs of the file, which are those of
// the SSH wire format; the private blob ends with padding.
func ppkPrivateKey(alg string, pub, priv []byte) (any, error) {
	switch alg {
	case ssh.KeyAlgoRSA:
		var p struct {
			Name string
			E, N *big.Int
		}
		var s struct {
			D, P, Q, Iqmp *big.Int
			Rest          []byte `ssh:"rest"`
		}
		if err := ssh.Unmarshal(pub, &p); err != nil {
			return nil, err
		}
		if err := ssh.Unmarshal(priv, &s); err != nil {
			return nil, err
		}
		if !p.E.IsInt64() || p.E.Int64() > 1<<31-1 {
			return nil, errPPKUnreadable
		}
		k := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: p.N, E: int(p.E.Int64())}, D: s.D, Primes: []*big.Int{s.P, s.Q}}
		if err := k.Validate(); err != nil {
			return nil, err
		}
		k.Precompute()
		return k, nil
	case ssh.KeyAlgoED25519:
		var s struct {
			Seed []byte
			Rest []byte `ssh:"rest"`
		}
		if err := ssh.Unmarshal(priv, &s); err != nil || len(s.Seed) != ed25519.SeedSize {
			return nil, errPPKUnreadable
		}
		return ed25519.NewKeyFromSeed(s.Seed), nil
	case ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		curve := map[string]elliptic.Curve{ssh.KeyAlgoECDSA256: elliptic.P256(), ssh.KeyAlgoECDSA384: elliptic.P384(), ssh.KeyAlgoECDSA521: elliptic.P521()}[alg]
		var s struct {
			D    *big.Int
			Rest []byte `ssh:"rest"`
		}
		if err := ssh.Unmarshal(priv, &s); err != nil {
			return nil, err
		}
		size := (curve.Params().BitSize + 7) / 8
		if s.D.Sign() <= 0 || s.D.BitLen() > size*8 {
			return nil, errPPKUnreadable
		}
		return ecdsa.ParseRawPrivateKey(curve, s.D.FillBytes(make([]byte, size)))
	}
	return nil, errPPKUnreadable
}
