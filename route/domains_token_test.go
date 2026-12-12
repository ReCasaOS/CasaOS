package route

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS-Common/utils/jwt"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/share"
	v1 "github.com/ReCasaOS/CasaOS/route/v1"
	"github.com/labstack/echo/v4"
)

// On the real router, with real tokens: the Cloudflare token is saved and removed with the access token in the
// header only, as every change of the domains. Who may call /v1/domains at all is the Gateway's allow table, which
// opens none of it to a member.
func TestTheCloudflareTokenRoutesWantTheAccessTokenInTheHeader(t *testing.T) {
	runtimePath := t.TempDir()
	private, public := signingKeys(t)
	jwks, err := jwt.GenerateJwksJSON(public)
	if err != nil {
		t.Fatal(err)
	}
	userService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(jwks) }))
	t.Cleanup(userService.Close)
	if err := os.WriteFile(filepath.Join(runtimePath, external.UserServiceAddressFilename), []byte(userService.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	previousConfig, previousDomains := config.CommonInfo, v1.Domains
	config.CommonInfo = &model.CommonModel{RuntimePath: runtimePath}
	v1.Domains = share.NewDomains(t.TempDir(), share.New(t.TempDir()))
	t.Cleanup(func() { config.CommonInfo, v1.Domains = previousConfig, previousDomains })

	access, err := jwt.GetAccessToken("owner", private, 1)
	if err != nil {
		t.Fatal(err)
	}
	e := InitV1Router()
	do := func(method, target, authorization string) int {
		request := httptest.NewRequest(method, target, strings.NewReader(`{"token":""}`))
		request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		if authorization != "" {
			request.Header.Set(echo.HeaderAuthorization, authorization)
		}
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, request)
		return recorder.Code
	}

	const path = "/v1/domains/dns/cloudflare"
	// past the token checks: an empty token is refused by the route itself (400), the removal done (200)
	if code := do(http.MethodPut, path, access); code != http.StatusBadRequest {
		t.Errorf("PUT with the access token = %d, want 400", code)
	}
	if code := do(http.MethodDelete, path, access); code != http.StatusOK {
		t.Errorf("DELETE with the access token = %d, want 200", code)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		if code := do(method, path+"?token="+access, ""); code != http.StatusUnauthorized {
			t.Errorf("%s with the token in the query = %d, want 401", method, code)
		}
	}
	if code := do(http.MethodGet, path+"?token="+access, ""); code != http.StatusOK {
		t.Errorf("GET with the token in the query = %d, want 200", code)
	}
}
