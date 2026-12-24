package route

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/jwt"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fleet"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/labstack/echo/v4"
)

// noNewerRelease is version.json advertising nothing newer than what is installed: the update has nothing to do.
type noNewerRelease struct{}

func (noNewerRelease) GetCasaosVersion() model.Version   { return model.Version{Version: "v0.0.1"} }
func (noNewerRelease) FetchCasaosVersion() model.Version { return model.Version{Version: "v0.0.1"} }

type tokenRepository struct{ fakeUpdateRepository }

func (tokenRepository) Casa() service.CasaService { return noNewerRelease{} }

type tokenCase struct {
	name, method, target, body, auth string
	upgrade                          bool
	want                             int
}

func callWith(e http.Handler, c tokenCase) int {
	request := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
	request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	if c.auth != "" {
		request.Header.Set(echo.HeaderAuthorization, c.auth)
	}
	if c.upgrade {
		request.Header.Set("Connection", "Upgrade")
		request.Header.Set("Upgrade", "websocket")
	}
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, request)
	return recorder.Code
}

// A link, an image, a download or a websocket cannot set a header, so a GET may carry the token in the address; a call that
// changes something can, and the address leaks into logs, histories and Referers. The refresh token only gets a new access token.
func TestTheV1TokenInTheQueryIsTakenOnlyOnAGetAndNeverTheRefreshToken(t *testing.T) {
	system := &fakeUpdateSystem{}
	access, refresh, _ := theTokensOfTheTests(t, system)
	service.MyService = tokenRepository{fakeUpdateRepository{system: system}}
	e := InitV1Router()

	const status, update, autoupdate = "/v1/sys/docker/update/status", "/v1/sys/update", "/v1/sys/autoupdate"
	for _, c := range []tokenCase{
		{"GET, the access token in the query", http.MethodGet, status + "?token=" + access, "", "", false, http.StatusOK},
		{"websocket upgrade, the access token in the query", http.MethodGet, status + "?token=" + access, "", "", true, http.StatusOK},
		{"GET, the access token in the header", http.MethodGet, status, "", access, false, http.StatusOK},
		{"PUT /v1/file, the access token in the query", http.MethodPut, "/v1/file?token=" + access, "", "", false, http.StatusUnauthorized},
		{"DELETE /v1/batch, the access token in the query", http.MethodDelete, "/v1/batch?token=" + access, "", "", false, http.StatusUnauthorized},
		// past the token: the handler wants paths
		{"DELETE /v1/batch, the access token in the header", http.MethodDelete, "/v1/batch", "", access, false, http.StatusBadRequest},
		{"POST /v1/sys/update, the access token in the query", http.MethodPost, update + "?token=" + access, "", "", false, http.StatusUnauthorized},
		{"POST /v1/sys/update, the access token in the header", http.MethodPost, update, "", access, false, http.StatusOK},
		// the check sends requests out: never reached here, where the tests have no network
		{"POST /v1/sys/update/check, the access token in the query", http.MethodPost, update + "/check?token=" + access, "", "", false, http.StatusUnauthorized},
		{"POST /v1/sys/update/check, the refresh token in the header", http.MethodPost, update + "/check", "", refresh, false, http.StatusUnauthorized},
		{"PUT /v1/sys/autoupdate, the access token in the query", http.MethodPut, autoupdate + "?token=" + access, "{", "", false, http.StatusUnauthorized},
		// past the token: the handler refuses the body
		{"PUT /v1/sys/autoupdate, the access token in the header", http.MethodPut, autoupdate, "{", access, false, http.StatusBadRequest},
		{"GET, the refresh token in the header", http.MethodGet, status, "", refresh, false, http.StatusUnauthorized},
		{"GET, the refresh token in the query", http.MethodGet, status + "?token=" + refresh, "", "", false, http.StatusUnauthorized},
		{"websocket upgrade, the refresh token in the query", http.MethodGet, status + "?token=" + refresh, "", "", true, http.StatusUnauthorized},
		{"POST /v1/sys/update, the refresh token in the header", http.MethodPost, update, "", refresh, false, http.StatusUnauthorized},
		{"PUT /v1/sys/autoupdate, the refresh token in the header", http.MethodPut, autoupdate, "{", refresh, false, http.StatusUnauthorized},
		// The fleet: a GET relay takes the token in the query (an image or a
		// download would); a PUT that joins a fleet wants it in the header, and
		// never the refresh token. Role off, so a request that passes the token
		// check reaches the handler and gets 404, never 401.
		{"GET relay, the access token in the query", http.MethodGet, "/v1/fleet/boxes/x/relay/v1/sys/os?token=" + access, "", "", false, http.StatusNotFound},
		{"PUT /v1/fleet/member, the access token in the query", http.MethodPut, "/v1/fleet/member?token=" + access, "{}", "", false, http.StatusUnauthorized},
		{"PUT /v1/fleet/member, the access token in the header", http.MethodPut, "/v1/fleet/member", "{}", access, false, http.StatusBadRequest},
		{"PUT /v1/fleet/member, the refresh token in the header", http.MethodPut, "/v1/fleet/member", "{}", refresh, false, http.StatusUnauthorized},
	} {
		if got := callWith(e, c); got != c.want {
			t.Errorf("%s: status = %d, want %d", c.name, got, c.want)
		}
	}
}

// The routes that put this box in a relay's private network, or move it to
// another, want the access token in the header like the other fleet PUTs. Past
// the token, each refuses its body (400) before anything is touched.
func TestRelayRoutesNeedHeaderToken(t *testing.T) {
	system := &fakeUpdateSystem{}
	access, refresh, _ := theTokensOfTheTests(t, system)
	service.MyService = tokenRepository{fakeUpdateRepository{system: system}}
	original := fleet.Default
	fleet.Default = fleet.New(t.TempDir())
	t.Cleanup(func() { fleet.Default = original })
	e := InitV1Router()

	const master, relay, both = "/v1/fleet/master", "/v1/fleet/relay", `{"enabled":true,"address":"https://m.example","relay":"https://relay.example"}`
	for _, c := range []tokenCase{
		{"PUT /v1/fleet/master, the access token in the query", http.MethodPut, master + "?token=" + access, both, "", false, http.StatusUnauthorized},
		{"PUT /v1/fleet/master, the access token in the header", http.MethodPut, master, both, access, false, http.StatusBadRequest},
		{"PUT /v1/fleet/master, the refresh token in the header", http.MethodPut, master, both, refresh, false, http.StatusUnauthorized},
		{"PUT /v1/fleet/relay, the access token in the query", http.MethodPut, relay + "?token=" + access, "{}", "", false, http.StatusUnauthorized},
		{"PUT /v1/fleet/relay, the access token in the header", http.MethodPut, relay, "{}", access, false, http.StatusBadRequest},
		{"PUT /v1/fleet/relay, the refresh token in the header", http.MethodPut, relay, "{}", refresh, false, http.StatusUnauthorized},
	} {
		if got := callWith(e, c); got != c.want {
			t.Errorf("%s: status = %d, want %d", c.name, got, c.want)
		}
	}
}

// A service of the box reaches a GET relay with the secret of the boot, from
// loopback: the JWT group lets it through, so the handler runs (404, role off)
// rather than 401.
func TestFleetRelayTakesTheInternalSecretFromLoopback(t *testing.T) {
	system := &fakeUpdateSystem{}
	_, _, secret := theTokensOfTheTests(t, system)
	service.MyService = tokenRepository{fakeUpdateRepository{system: system}}
	e := InitV1Router()
	request := httptest.NewRequest(http.MethodGet, "/v1/fleet/boxes/x/relay/v1/sys/os", nil)
	request.Header.Set(echo.HeaderAuthorization, secret)
	request.RemoteAddr = "127.0.0.1:40000"
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, request)
	if recorder.Code == http.StatusUnauthorized {
		t.Fatalf("an internal request was refused: %d", recorder.Code)
	}
}

func TestTheV2TokenInTheQueryIsTakenOnlyOnAGetAndNeverTheRefreshToken(t *testing.T) {
	access, refresh, _ := theTokensOfTheTests(t, &fakeUpdateSystem{})
	e := InitV2Router()

	const zt, upload, body = "/v2/casaos/zt/n1/status", "/v2/casaos/file/upload", `{"status":"online"}`
	for _, c := range []tokenCase{
		{"PUT, the access token in the header", http.MethodPut, zt, body, access, false, http.StatusOK},
		{"PUT, the access token in the query", http.MethodPut, zt + "?token=" + access, body, "", false, http.StatusUnauthorized},
		{"POST, the access token in the query", http.MethodPost, upload + "?token=" + access, "", "", false, http.StatusUnauthorized},
		// past the token: the request validation wants the chunk's parameters
		{"GET, the access token in the query", http.MethodGet, upload + "?token=" + access, "", "", false, http.StatusBadRequest},
		{"GET, the refresh token in the query", http.MethodGet, upload + "?token=" + refresh, "", "", false, http.StatusUnauthorized},
		{"PUT, the refresh token in the header", http.MethodPut, zt, body, refresh, false, http.StatusUnauthorized},
	} {
		if got := callWith(e, c); got != c.want {
			t.Errorf("%s: status = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestTheFileOfV3TakesTheAccessTokenAndNotTheRefreshToken(t *testing.T) {
	access, refresh, _ := theTokensOfTheTests(t, &fakeUpdateSystem{})
	asAccount(t, "admin")
	path := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler := InitFile()
	for _, c := range []struct {
		name, token string
		want        int
	}{
		{"the access token", access, http.StatusOK},
		{"the refresh token", refresh, http.StatusUnauthorized},
		{"no token", "", http.StatusUnauthorized},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v3/file?"+url.Values{"token": {c.token}, "path": {path}}.Encode(), nil))
		if recorder.Code != c.want || (c.want == http.StatusOK && recorder.Body.String() != "hello") {
			t.Errorf("%s: status = %d, body = %q; want %d", c.name, recorder.Code, recorder.Body, c.want)
		}
	}
}

// Only the access token the user service mints (issuer "casaos") opens the core: a token signed with the same key and any
// other issuer, or none, is refused, wherever it is parsed.
func TestOnlyTheAccessIssuerIsTaken(t *testing.T) {
	system := &fakeUpdateSystem{}
	theTokensOfTheTests(t, system)
	private, _ := signingKeys(t)
	e, file := InitV1Router(), InitFile()
	for _, issuer := range []string{"", "other", "Casaos"} {
		token, err := jwt.GenerateToken("owner", private, 1, issuer, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if got := callWith(e, tokenCase{method: http.MethodGet, target: "/v1/sys/docker/update/status", auth: token}); got != http.StatusUnauthorized {
			t.Errorf("issuer %q, v1 GET: status = %d, want 401", issuer, got)
		}
		if got := callWith(e, tokenCase{method: http.MethodGet, target: "/v1/sys/docker/update/status?token=" + token}); got != http.StatusUnauthorized {
			t.Errorf("issuer %q, v1 GET with the query: status = %d, want 401", issuer, got)
		}
		recorder := httptest.NewRecorder()
		file.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v3/file?"+url.Values{"token": {token}, "path": {"/etc/hostname"}}.Encode(), nil))
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("issuer %q, /v3/file: status = %d, want 401", issuer, recorder.Code)
		}
	}
}
