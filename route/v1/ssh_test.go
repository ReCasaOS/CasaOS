package v1

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/labstack/echo/v4"
	"golang.org/x/crypto/ssh"
)

// a key-only box: "ubuntu" logs in with goodKey (or one of the extra keys) and nothing else, "pwuser" with a password
type testBox struct {
	port    string
	goodKey ed25519.PrivateKey
	// the user of each shell opened. The shell writes nothing: the helper's output
	// buffer, CasaOS-Common's, is read and written without a lock (-race in CI).
	shells chan string
	// password attempts the box received
	passwords atomic.Int32
	hostKey   ssh.PublicKey
}

func newTestBox(t *testing.T, extra ...ssh.PublicKey) *testBox {
	t.Helper()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := ssh.NewSignerFromKey(hostPriv)
	_, goodKey, _ := ed25519.GenerateKey(rand.Reader)
	goodPub, _ := ssh.NewPublicKey(goodKey.Public())
	box := &testBox{goodKey: goodKey, shells: make(chan string, 4), hostKey: hostSigner.PublicKey()}
	// the core trusts this server as the box's own sshd
	old := boxHostKeys
	boxHostKeys = func() []ssh.PublicKey { return []ssh.PublicKey{box.hostKey} }
	t.Cleanup(func() { boxHostKeys = old })
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() != "ubuntu" {
				return nil, errRefused
			}
			for _, ok := range append([]ssh.PublicKey{goodPub}, extra...) {
				if bytes.Equal(k.Marshal(), ok.Marshal()) {
					return nil, nil
				}
			}
			return nil, errRefused
		},
		PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			box.passwords.Add(1)
			if c.User() == "pwuser" && string(p) == "pw" {
				return nil, nil
			}
			return nil, errRefused
		},
	}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	box.port = strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go box.serve(c, cfg)
		}
	}()
	return box
}

var errRefused = &net.AddrError{Err: "refused"}

func (b *testBox) serve(c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		c.Close()
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		_, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range creqs {
				r.Reply(true, nil)
				if r.Type == "shell" {
					b.shells <- sc.User()
				}
			}
		}()
	}
}

func pemKey(t *testing.T, k ed25519.PrivateKey, passphrase string) string {
	t.Helper()
	var b *pem.Block
	var err error
	if passphrase == "" {
		b, err = ssh.MarshalPrivateKey(k, "")
	} else {
		b, err = ssh.MarshalPrivateKeyWithPassphrase(k, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(b))
}

func postLogin(t *testing.T, body map[string]string) (int, map[string]any) {
	t.Helper()
	j, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/v1/sys/ssh-login", bytes.NewReader(j))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	if err := PostSshLogin(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	var res map[string]any
	json.Unmarshal(rec.Body.Bytes(), &res)
	return rec.Code, res
}

func reasonOf(res map[string]any) string {
	d, _ := res["data"].(map[string]any)
	r, _ := d["reason"].(string)
	return r
}

func TestSshLoginWithKey(t *testing.T) {
	box := newTestBox(t)
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	closed := func() string {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		p := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		ln.Close()
		return p
	}()
	cases := []struct {
		name   string
		body   map[string]string
		code   int
		reason string
	}{
		{"key", map[string]string{"username": "ubuntu", "port": box.port, "private_key": pemKey(t, box.goodKey, "")}, 200, ""},
		{"key with Windows line ends", map[string]string{"username": "ubuntu", "port": box.port, "private_key": strings.ReplaceAll(pemKey(t, box.goodKey, ""), "\n", "\r\n")}, 200, ""},
		{"key and passphrase", map[string]string{"username": "ubuntu", "port": box.port, "private_key": pemKey(t, box.goodKey, "pp"), "passphrase": "pp"}, 200, ""},
		{"passphrase for a key without one", map[string]string{"username": "ubuntu", "port": box.port, "private_key": pemKey(t, box.goodKey, ""), "passphrase": "pp"}, 200, ""},
		{"passphrase missing", map[string]string{"username": "ubuntu", "port": box.port, "private_key": pemKey(t, box.goodKey, "pp")}, 400, "passphrase_needed"},
		{"wrong passphrase", map[string]string{"username": "ubuntu", "port": box.port, "private_key": pemKey(t, box.goodKey, "pp"), "passphrase": "nope"}, 400, "wrong_passphrase"},
		{"not a key", map[string]string{"username": "ubuntu", "port": box.port, "private_key": "hello"}, 400, "key_unreadable"},
		{"other key", map[string]string{"username": "ubuntu", "port": box.port, "private_key": pemKey(t, otherKey, "")}, 400, "refused"},
		{"unknown user", map[string]string{"username": "nobody", "port": box.port, "private_key": pemKey(t, box.goodKey, "")}, 400, "refused"},
		{"port closed", map[string]string{"username": "ubuntu", "port": closed, "private_key": pemKey(t, box.goodKey, "")}, 400, "port_closed"},
		{"password still works", map[string]string{"username": "pwuser", "port": box.port, "password": "pw"}, 200, ""},
		{"wrong password", map[string]string{"username": "pwuser", "port": box.port, "password": "x"}, 400, "refused"},
		{"no secret", map[string]string{"username": "ubuntu", "port": box.port}, 400, ""},
		{"both secrets", map[string]string{"username": "ubuntu", "port": box.port, "password": "pw", "private_key": "k"}, 400, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, res := postLogin(t, c.body)
			if code != c.code || reasonOf(res) != c.reason {
				t.Fatalf("got %d %v, want %d %q", code, res, c.code, c.reason)
			}
		})
	}
}

func wsServer(t *testing.T) string {
	t.Helper()
	e := echo.New()
	e.GET("/v1/sys/wsssh", WsSsh)
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/sys/wsssh"
}

// shellOpened waits for the box to open a shell for user.
func (b *testBox) shellOpened(t *testing.T, user string) {
	t.Helper()
	select {
	case got := <-b.shells:
		if got != user {
			t.Fatalf("shell for %q, want %q", got, user)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no shell for %q", user)
	}
}

func TestWsSshFirstMessageLogin(t *testing.T) {
	box := newTestBox(t)
	url := wsServer(t)
	for _, first := range []map[string]string{
		{"type": "login", "private_key": pemKey(t, box.goodKey, "pp"), "passphrase": "pp"},
		{"type": "login", "password": "pw"},
	} {
		user := "ubuntu"
		if first["password"] != "" {
			user = "pwuser"
		}
		c, _, err := websocket.DefaultDialer.Dial(url+"?username="+user+"&port="+box.port, nil)
		if err != nil {
			t.Fatal(err)
		}
		j, _ := json.Marshal(first)
		c.WriteMessage(websocket.TextMessage, j)
		box.shellOpened(t, user)
		c.Close()
	}
}

func TestWsSshPingsAnIdleShell(t *testing.T) {
	every := wsPingEvery
	wsPingEvery = 20 * time.Millisecond
	t.Cleanup(func() { wsPingEvery = every })
	box := newTestBox(t)
	c, _, err := websocket.DefaultDialer.Dial(wsServer(t)+"?username=pwuser&port="+box.port+"&password=pw", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pings := make(chan struct{}, 1)
	c.SetPingHandler(func(string) error {
		select {
		case pings <- struct{}{}:
		default:
		}
		return nil
	})
	// the handler runs while the socket is read
	go func() {
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}()
	select {
	case <-pings:
	case <-time.After(5 * time.Second):
		t.Fatal("no ping on an idle shell")
	}
}

func TestWsSshPasswordInQueryStillWorks(t *testing.T) {
	box := newTestBox(t)
	c, _, err := websocket.DefaultDialer.Dial(wsServer(t)+"?username=pwuser&password=pw&port="+box.port, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	box.shellOpened(t, "pwuser")
}

func TestWsSshRefusedKeyClosesWithReason(t *testing.T) {
	box := newTestBox(t)
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	c, _, err := websocket.DefaultDialer.Dial(wsServer(t)+"?username=ubuntu&port="+box.port, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	j, _ := json.Marshal(map[string]string{"type": "login", "private_key": pemKey(t, otherKey, "")})
	c.WriteMessage(websocket.TextMessage, j)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			if ce, ok := err.(*websocket.CloseError); !ok || ce.Text != "ssh login failed" {
				t.Fatalf("closed with %v", err)
			}
			return
		}
	}
}

func TestWsSshNoFirstMessageCloses(t *testing.T) {
	old := wsLoginWait
	wsLoginWait = 300 * time.Millisecond
	defer func() { wsLoginWait = old }()
	box := newTestBox(t)
	c, _, err := websocket.DefaultDialer.Dial(wsServer(t)+"?username=ubuntu&port="+box.port, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			if _, ok := err.(*websocket.CloseError); !ok {
				t.Fatalf("not closed by the box: %v", err)
			}
			return
		}
	}
}

// A failed login used to be retried at once and forever, after the browser had gone too.
func TestWsSshEndsAtTheFirstFailedLogin(t *testing.T) {
	// WsSsh looks for an ssh binary first: any executable of that name will do.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	// the login with no password waits for its first message: not for long here
	defer func(old time.Duration) { wsLoginWait = old }(wsLoginWait)
	wsLoginWait = 300 * time.Millisecond

	// a port nothing listens on: the login is refused at once
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	for _, query := range []string{
		"username=u&password=p&port=" + strconv.Itoa(port),
		"username=u&password=&port=" + strconv.Itoa(port),
	} {
		returned := make(chan struct{})
		e := echo.New()
		e.GET("/v1/sys/wsssh", func(ctx echo.Context) error {
			defer close(returned)
			return WsSsh(ctx)
		})
		server := httptest.NewServer(e)

		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/sys/wsssh?"+query, nil)
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		messages := 0
		for {
			_, _, err := conn.ReadMessage()
			if err != nil {
				// a close frame with the reason, not a bare drop (1006) that the browser cannot explain
				var closed *websocket.CloseError
				if !errors.As(err, &closed) || closed.Code == websocket.CloseAbnormalClosure || closed.Text == "" {
					t.Errorf("%s: the socket ended with %v, want a close frame with a reason", query, err)
				}
				break
			}
			if messages++; messages > 10 {
				conn.Close()
				server.Close()
				t.Fatalf("%s: the login is retried (%d messages and counting)", query, messages)
			}
		}
		conn.Close()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: WsSsh did not return", query)
		}
		server.Close()
	}
}

// The terminal logs in to this box's sshd only: a server on that port without one of the
// box's host keys is refused before any password or key signature is sent.
func TestSshLoginChecksTheBoxHostKey(t *testing.T) {
	box := newTestBox(t)
	_, otherHost, _ := ed25519.GenerateKey(rand.Reader)
	otherPub, _ := ssh.NewPublicKey(otherHost.Public())

	boxHostKeys = func() []ssh.PublicKey { return []ssh.PublicKey{otherPub} }
	for _, body := range []map[string]string{
		{"username": "pwuser", "port": box.port, "password": "pw"},
		{"username": "ubuntu", "port": box.port, "private_key": pemKey(t, box.goodKey, "")},
	} {
		code, res := postLogin(t, body)
		if code != 400 || reasonOf(res) != "host_key_mismatch" {
			t.Fatalf("got %d %v, want host_key_mismatch", code, res)
		}
	}
	if n := box.passwords.Load(); n != 0 {
		t.Fatalf("the server got %d password attempts", n)
	}
	select {
	case u := <-box.shells:
		t.Fatalf("a shell was opened for %q", u)
	default:
	}

	boxHostKeys = func() []ssh.PublicKey { return nil }
	if code, res := postLogin(t, map[string]string{"username": "pwuser", "port": box.port, "password": "pw"}); code != 400 || reasonOf(res) != "host_key_unknown" {
		t.Fatalf("got %d %v, want host_key_unknown", code, res)
	}

	boxHostKeys = func() []ssh.PublicKey { return []ssh.PublicKey{otherPub, box.hostKey} }
	if code, res := postLogin(t, map[string]string{"username": "pwuser", "port": box.port, "password": "pw"}); code != 200 {
		t.Fatalf("got %d %v with the box's key in the set", code, res)
	}
}

// A host key is read from its .pub, or from the private key when there is no .pub.
func TestReadHostKeys(t *testing.T) {
	dir := t.TempDir()
	_, a, _ := ed25519.GenerateKey(rand.Reader)
	_, b, _ := ed25519.GenerateKey(rand.Reader)
	aPub, _ := ssh.NewPublicKey(a.Public())
	bPub, _ := ssh.NewPublicKey(b.Public())
	withPub := filepath.Join(dir, "ssh_host_a_key")
	if err := os.WriteFile(withPub+".pub", ssh.MarshalAuthorizedKey(aPub), 0o644); err != nil {
		t.Fatal(err)
	}
	privOnly := filepath.Join(dir, "custom_host_key")
	if err := os.WriteFile(privOnly, []byte(pemKey(t, b, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	got := readHostKeys([]string{withPub, privOnly, filepath.Join(dir, "missing")})
	if len(got) != 2 || !bytes.Equal(got[0].Marshal(), aPub.Marshal()) || !bytes.Equal(got[1].Marshal(), bPub.Marshal()) {
		t.Fatalf("read %d keys", len(got))
	}
}

func TestSshdHostKeyPaths(t *testing.T) {
	got := hostKeyLines("port 22\nhostkey /etc/ssh/ssh_host_rsa_key\nhostkey /srv/keys/host_ed25519\nhostkeyalgorithms x\n")
	if strings.Join(got, ",") != "/etc/ssh/ssh_host_rsa_key,/srv/keys/host_ed25519" {
		t.Fatalf("got %v", got)
	}
}
