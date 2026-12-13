package v1

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/common_err"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	sshHelper "github.com/ReCasaOS/CasaOS-Common/utils/ssh"
	"github.com/ReCasaOS/CasaOS/pkg/utils"
	"github.com/labstack/echo/v4"
	"golang.org/x/crypto/ssh"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	modelCommon "github.com/ReCasaOS/CasaOS-Common/model"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:   1024,
	WriteBufferSize:  1024,
	CheckOrigin:      func(r *http.Request) bool { return true },
	HandshakeTimeout: time.Duration(time.Second * 5),
}

// sshLogin is a Terminal login: a password or a private key (OpenSSH, PEM or PuTTY .ppk), for this connection only.
type sshLogin struct {
	Type       string `json:"type"`
	Username   string `json:"username"`
	Port       string `json:"port"`
	Password   string `json:"password"`
	PrivateKey string `json:"private_key"`
	Passphrase string `json:"passphrase"`
}

func (l sshLogin) method() string {
	if l.PrivateKey != "" {
		return "key"
	}
	return "password"
}

// valid: a user, a port, and exactly one of password and key
func (l sshLogin) valid() bool {
	return l.Username != "" && l.Port != "" && (l.Password == "") != (l.PrivateKey == "")
}

// loginError says why a login failed, as a reason the dashboard acts on and a sentence it shows.
type loginError struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

var errNotBoxHostKey = errors.New("not one of this box's SSH host keys")

// boxHostKeys gives the public host keys of this box's sshd.
var boxHostKeys = func() []ssh.PublicKey {
	paths := sshdHostKeyPaths()
	defaults, _ := filepath.Glob("/etc/ssh/ssh_host_*_key")
	return readHostKeys(append(paths, defaults...))
}

// sshdHostKeyPaths asks sshd where its host keys are (HostKey may point anywhere); it needs root, as the core runs.
func sshdHostKeyPaths() []string {
	for _, bin := range []string{"sshd", "/usr/sbin/sshd"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := exec.CommandContext(ctx, bin, "-T").Output()
		cancel()
		if err == nil {
			return hostKeyLines(string(out))
		}
	}
	return nil
}

// hostKeyLines picks the paths of the "hostkey" lines of sshd -T.
func hostKeyLines(config string) []string {
	var paths []string
	for _, line := range strings.Split(config, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "hostkey" {
			paths = append(paths, f[1])
		}
	}
	return paths
}

// readHostKeys reads each host key from its .pub, or from the private key itself when there is no .pub.
func readHostKeys(paths []string) []ssh.PublicKey {
	var keys []ssh.PublicKey
	for _, p := range paths {
		if b, err := os.ReadFile(p + ".pub"); err == nil {
			if k, _, _, _, err := ssh.ParseAuthorizedKey(b); err == nil {
				keys = append(keys, k)
				continue
			}
		}
		if b, err := os.ReadFile(p); err == nil {
			if signer, err := ssh.ParsePrivateKey(b); err == nil {
				keys = append(keys, signer.PublicKey())
			}
		}
	}
	return keys
}

// dialBox logs in to the SSH server of this box, never another host.
func dialBox(l sshLogin) (*ssh.Client, *loginError) {
	auth := ssh.Password(l.Password)
	if l.PrivateKey != "" {
		// a key pasted on Windows ends its lines with \r\n
		key := []byte(strings.ReplaceAll(strings.TrimSpace(l.PrivateKey), "\r", ""))
		var signer ssh.Signer
		var err error
		if bytes.HasPrefix(key, []byte(ppkPrefix)) {
			signer, err = parsePPK(key, []byte(l.Passphrase))
		} else if l.Passphrase == "" {
			signer, err = ssh.ParsePrivateKey(key)
		} else {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(l.Passphrase))
			if err != nil && (err.Error() == "ssh: not an encrypted key" || err.Error() == "ssh: key is not password protected") {
				// a passphrase given for a key that has none: the key alone is enough
				signer, err = ssh.ParsePrivateKey(key)
			}
		}
		var missing *ssh.PassphraseMissingError
		switch {
		case errors.As(err, &missing):
			return nil, &loginError{"passphrase_needed", "This key is protected by a passphrase."}
		case errors.Is(err, errPPKv2):
			return nil, &loginError{"ppk_v2_unsupported", "This PuTTY key file is in the older format (version 2), which the terminal does not take. Open it in PuTTYgen 0.75 or later (Load), check Key > Parameters for saving key files > PPK file version 3, then Save private key, and use the new file."}
		case errors.Is(err, x509.IncorrectPasswordError):
			return nil, &loginError{"wrong_passphrase", "The passphrase does not open this key."}
		case err != nil:
			return nil, &loginError{"key_unreadable", "This is not a private key in OpenSSH, PEM or PuTTY (.ppk) format, or its type is not supported."}
		}
		auth = ssh.PublicKeys(signer)
	}
	hostKeys := boxHostKeys()
	if len(hostKeys) == 0 {
		return nil, &loginError{"host_key_unknown", "The host keys of this box's SSH server cannot be read, so the terminal cannot check that it talks to it."}
	}
	client, err := ssh.Dial("tcp", net.JoinHostPort("127.0.0.1", l.Port), &ssh.ClientConfig{
		Timeout: 5 * time.Second,
		User:    l.Username,
		Auth:    []ssh.AuthMethod{auth},
		// this box's sshd and nothing else: the handshake stops before any secret is sent
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			for _, k := range hostKeys {
				if bytes.Equal(k.Marshal(), key.Marshal()) {
					return nil
				}
			}
			return errNotBoxHostKey
		},
	})
	var netErr net.Error
	switch {
	case err == nil:
		return client, nil
	case errors.Is(err, errNotBoxHostKey):
		return nil, &loginError{"host_key_mismatch", "The SSH server on port " + l.Port + " is not this box's own: its host key is not one of this box's."}
	case errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &netErr) && netErr.Timeout():
		return nil, &loginError{"port_closed", "No SSH server answers on port " + l.Port + " of this box."}
	case strings.Contains(err.Error(), "unable to authenticate"):
		// sshd does not tell an unknown user from a refused key or password
		return nil, &loginError{"refused", "The box refused this user with this " + l.method() + "."}
	}
	logger.Error("connect ssh error", zap.Any("error", err))
	return nil, &loginError{"failed", "Please check if the username and port are correct, and make sure that ssh server is installed."}
}

// auditLogin leaves a line in the core's log, which the Logs tab next to the Terminal shows; never the secret.
func auditLogin(ctx echo.Context, l sshLogin, failure *loginError) {
	result := "ok"
	if failure != nil {
		result = failure.Reason
	}
	logger.Info("terminal login", zap.String("user", l.Username), zap.String("port", l.Port), zap.String("method", l.method()), zap.String("result", result), zap.String("from", ctx.RealIP()))
}

func PostSshLogin(ctx echo.Context) error {
	var l sshLogin
	_ = ctx.Bind(&l)
	if !l.valid() {
		return ctx.JSON(common_err.CLIENT_ERROR, modelCommon.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS), Data: "Username, port and a password or a private key are needed"})
	}
	client, failure := dialBox(l)
	if failure != nil {
		auditLogin(ctx, l, failure) // the socket logs the logins that open a terminal
		return ctx.JSON(common_err.CLIENT_ERROR, modelCommon.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.CLIENT_ERROR), Data: failure})
	}
	client.Close()
	return ctx.JSON(common_err.SUCCESS, modelCommon.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

// closeWith ends the socket with a close frame that says why, which the browser can show instead of a bare 1006.
func closeWith(wsConn *websocket.Conn, reason string) {
	_ = wsConn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason), time.Now().Add(time.Second))
	wsConn.Close()
}

// how long the socket waits for its login message, and how big that message may be
var wsLoginWait = 10 * time.Second

const wsLoginMaxBytes = 64 << 10

// A shell where nothing is typed or printed sends nothing, and a reverse proxy cuts a silent
// websocket (nginx after 60 s by default): a ping holds it open, and the browser answers it itself.
var wsPingEvery = 30 * time.Second

// pingWs pings until done is closed or the socket takes no more. WriteControl may run beside the writer of the output.
func pingWs(wsConn *websocket.Conn, done <-chan struct{}) {
	tick := time.NewTicker(wsPingEvery)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			// a timeout behind a long write of the shell is not fatal: keep pinging until done
			_ = wsConn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
		}
	}
}

// readWsLogin reads the login the dashboard sends as the socket's first message.
func readWsLogin(wsConn *websocket.Conn, l *sshLogin) bool {
	wsConn.SetReadLimit(wsLoginMaxBytes)
	_ = wsConn.SetReadDeadline(time.Now().Add(wsLoginWait))
	_, msg, err := wsConn.ReadMessage()
	if err != nil {
		return false
	}
	var first sshLogin
	if json.Unmarshal(msg, &first) != nil || first.Type != "login" {
		return false
	}
	l.Password, l.PrivateKey, l.Passphrase = first.Password, first.PrivateKey, first.Passphrase
	wsConn.SetReadLimit(0)
	_ = wsConn.SetReadDeadline(time.Time{})
	return true
}

func WsSsh(ctx echo.Context) error {
	_, e := exec.LookPath("ssh")
	if e != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, modelCommon.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: "ssh server not found"})
	}

	l := sshLogin{Username: ctx.QueryParam("username"), Port: ctx.QueryParam("port"), Password: ctx.QueryParam("password")}
	wsConn, err := upgrader.Upgrade(ctx.Response().Writer, ctx.Request(), nil)
	if err != nil {
		return nil // the upgrader has answered the request
	}
	logBuff := new(bytes.Buffer)

	quitChan := make(chan bool, 3)
	cols, _ := strconv.Atoi(utils.DefaultQuery(ctx, "cols", "200"))
	rows, _ := strconv.Atoi(utils.DefaultQuery(ctx, "rows", "32"))
	// a dashboard of before #262 puts the password in the address; this one sends it first on the socket
	if l.Password == "" && !readWsLogin(wsConn, &l) {
		closeWith(wsConn, "no login received")
		return nil
	}
	// One attempt: the browser asks again if it wants to. Retrying at once looped forever, after the browser had gone too.
	if !l.valid() {
		wsConn.WriteMessage(websocket.TextMessage, []byte("username, port and a password or a private key are needed"))
		closeWith(wsConn, "username, password or port is empty")
		return nil
	}
	client, failure := dialBox(l)
	auditLogin(ctx, l, failure)
	l.Password, l.PrivateKey, l.Passphrase = "", "", ""
	if failure != nil {
		wsConn.WriteMessage(websocket.TextMessage, []byte(failure.Message))
		wsConn.WriteMessage(websocket.TextMessage, []byte("\r\n\x1b[0m"))
		closeWith(wsConn, "ssh login failed")
		return nil
	}
	defer client.Close()

	ssConn, err := sshHelper.NewSshConn(cols, rows, client)
	if err != nil {
		wsConn.WriteMessage(websocket.TextMessage, []byte(err.Error()))
		closeWith(wsConn, "ssh session failed")
		return nil
	}
	defer ssConn.Close()

	go ssConn.ReceiveWsMsg(wsConn, logBuff, quitChan)
	go ssConn.SendComboOutput(wsConn, quitChan)
	go ssConn.SessionWait(quitChan)
	done := make(chan struct{})
	defer close(done)
	go pingWs(wsConn, done)

	<-quitChan
	return nil
}
