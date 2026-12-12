package v1

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/share"
	"github.com/labstack/echo/v4"
)

// useDomains swaps Domains for one of its own, beside a Gateway that takes every list and AppManagement with
// jellyfin (port 8096).
func useDomains(t *testing.T) {
	t.Helper()
	runtimePath := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/app_management/compose":
			_, _ = w.Write([]byte(`{"data":{"jellyfin":{"store_info":{"port_map":"8096"}}}}`))
		case r.Method == http.MethodPut && r.URL.Path == "/v1/gateway/domains":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), `"local_only":true`) || strings.Contains(string(body), `"dashboard":true`) {
				_, _ = w.Write([]byte(`{"success":200,"data":{"local_only":true,"dashboard":true}}`)) // it keeps them
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	for _, file := range []string{external.AppManageURLFilename, external.ManagementURLFilename} {
		if err := os.WriteFile(filepath.Join(runtimePath, file), []byte(server.URL), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := share.New(t.TempDir())
	s.RuntimePath = func() string { return runtimePath }
	original := Domains
	Domains = share.NewDomains(t.TempDir(), s)
	t.Cleanup(func() { Domains = original })
}

// callDomains calls handler from a local address or not, as the Gateway says with its header.
func callDomains(t *testing.T, handler echo.HandlerFunc, method, target, body string, local bool, host string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	if local {
		req.Header.Set(localHeader, "1")
	}
	rec := httptest.NewRecorder()
	ctx := echo.New().NewContext(req, rec)
	if host != "" {
		ctx.SetParamNames("host")
		ctx.SetParamValues(host)
	}
	if err := handler(ctx); err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	var result model.Result
	json.Unmarshal(rec.Body.Bytes(), &result)
	data, _ := result.Data.(map[string]any)
	return rec.Code, data
}

func TestDomainRoutesKeepTheOwnerInFromOutside(t *testing.T) {
	useDomains(t)

	code, data := callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"app.example.com","app":"jellyfin"}`, false, "")
	if code != http.StatusOK || data["dashboard_public"] != true || data["locked"] != false || data["caller_local"] != false {
		t.Fatalf("first domain from outside: %d %v", code, data)
	}
	if code, _ := callDomains(t, PutDomainsAccess, http.MethodPut, "/v1/domains/access", `{"dashboard_public":false}`, false, ""); code != http.StatusConflict {
		t.Fatalf("closing the dashboard from outside: %d", code)
	}
	code, data = callDomains(t, PutDomainsAccess, http.MethodPut, "/v1/domains/access", `{"dashboard_public":false}`, true, "")
	if code != http.StatusOK || data["locked"] != true || data["caller_local"] != true {
		t.Fatalf("closing the dashboard from home: %d %v", code, data)
	}
	if code, _ := callDomains(t, PutDomainsAccess, http.MethodPut, "/v1/domains/access", `{}`, true, ""); code != http.StatusBadRequest {
		t.Fatalf("no dashboard_public: %d", code)
	}
}

func TestDomainRoutesMapRefusals(t *testing.T) {
	useDomains(t)
	if code, _ := callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"app.example.com","app":"jellyfin"}`, true, ""); code != http.StatusOK {
		t.Fatalf("add: %d", code)
	}
	for _, c := range []struct {
		name    string
		handler echo.HandlerFunc
		method  string
		body    string
		host    string
		want    int
	}{
		{"not a name", PostDomain, http.MethodPost, `{"host":"10.0.0.1","app":"jellyfin"}`, "", http.StatusBadRequest},
		{"twice", PostDomain, http.MethodPost, `{"host":"app.example.com","app":"jellyfin"}`, "", http.StatusConflict},
		{"an app not installed", PostDomain, http.MethodPost, `{"host":"tv.example.com","app":"plex"}`, "", http.StatusNotFound},
		{"a port not published", PostDomain, http.MethodPost, `{"host":"tv.example.com","app":"jellyfin","port":"22"}`, "", http.StatusBadRequest},
		{"remove an unknown one", DeleteDomain, http.MethodDelete, "", "tv.example.com", http.StatusNotFound},
		{"retry an unknown one", PostDomainRetry, http.MethodPost, "", "tv.example.com", http.StatusNotFound},
		{"import with no body", PutDomainCertificate, http.MethodPut, `{`, "app.example.com", http.StatusBadRequest},
	} {
		if code, _ := callDomains(t, c.handler, c.method, "/v1/domains", c.body, true, c.host); code != c.want {
			t.Errorf("%s: %d, want %d", c.name, code, c.want)
		}
	}
	if code, data := callDomains(t, DeleteDomain, http.MethodDelete, "/v1/domains/app.example.com", "", true, "app.example.com"); code != http.StatusOK || len(data["domains"].([]any)) != 0 {
		t.Fatalf("remove: %d %v", code, data)
	}
}

// fakeCloudflareZones answers the zones a token sees, as Cloudflare's API does
// (developers.cloudflare.com/api/resources/zones/methods/list/): example.com for token, and refuses any other.
func fakeCloudflareZones(t *testing.T, token string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":6003,"message":"Invalid request headers"}],"messages":[],"result":null}`))
			return
		}
		zones := `[{"id":"z1","name":"example.com","name_servers":["ada.ns.cloudflare.com"],"status":"active"}]`
		if name := r.URL.Query().Get("name"); name != "" && name != "example.com" {
			zones = `[]`
		}
		_, _ = w.Write([]byte(`{"success":true,"errors":[],"messages":[],"result":` + zones + `}`))
	}))
	t.Cleanup(server.Close)
	t.Setenv("CASAOS_CLOUDFLARE_API", server.URL)
}

// callRaw is callDomains with the whole body, as sent.
func callRaw(t *testing.T, handler echo.HandlerFunc, method, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, "/v1/domains/dns/cloudflare", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	if err := handler(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	return rec.Code, rec.Body.String()
}

func TestTheCloudflareTokenIsSavedAndNeverAnswered(t *testing.T) {
	useDomains(t)
	const token = "tok-Sentinel-0123456789abcdefghijklmnop"
	fakeCloudflareZones(t, token)

	code, body := callRaw(t, PutDomainsCloudflare, http.MethodPut, `{"token":"`+token+`"}`)
	if code != http.StatusOK || !strings.Contains(body, `"cloudflare":{"set":true,"zones":["example.com"]}`) {
		t.Fatalf("save: %d %s", code, body)
	}
	for _, c := range []struct {
		name    string
		handler echo.HandlerFunc
		method  string
		body    string
		want    int
	}{
		{"read", GetDomainsCloudflare, http.MethodGet, "", http.StatusOK},
		{"a body that does not read", PutDomainsCloudflare, http.MethodPut, `{"token":"` + token, http.StatusBadRequest},
		{"a token Cloudflare refuses", PutDomainsCloudflare, http.MethodPut, `{"token":"x` + token + `"}`, http.StatusBadRequest},
		{"the whole list", GetDomains, http.MethodGet, "", http.StatusOK},
	} {
		code, body := callRaw(t, c.handler, c.method, c.body)
		if code != c.want || strings.Contains(body, "Sentinel") {
			t.Errorf("%s: %d %s", c.name, code, body)
		}
	}

	code, data := callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"app.example.com","app":"jellyfin","challenge":"dns"}`, true, "")
	if code != http.StatusOK || data["domains"].([]any)[0].(map[string]any)["challenge"] != "dns" {
		t.Fatalf("add by DNS: %d %v", code, data)
	}
	if code, _ := callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"app.example.net","app":"jellyfin","challenge":"dns"}`, true, ""); code != http.StatusBadRequest {
		t.Fatalf("a zone the token does not see: %d", code)
	}
	if code, _ := callRaw(t, DeleteDomainsCloudflare, http.MethodDelete, ""); code != http.StatusConflict {
		t.Fatalf("remove while used: %d", code)
	}
	if code, _ := callDomains(t, DeleteDomain, http.MethodDelete, "/v1/domains/app.example.com", "", true, "app.example.com"); code != http.StatusOK {
		t.Fatalf("remove the domain: %d", code)
	}
	if code, body := callRaw(t, DeleteDomainsCloudflare, http.MethodDelete, ""); code != http.StatusOK || !strings.Contains(body, `"cloudflare":{"set":false,"zones":[]}`) {
		t.Fatalf("remove: %d %s", code, body)
	}
}

func TestADomainUnderAWildcardThroughTheRoutes(t *testing.T) {
	useDomains(t)
	const token = "tok-Sentinel-0123456789abcdefghijklmnop"
	fakeCloudflareZones(t, token)
	if code, body := callRaw(t, PutDomainsCloudflare, http.MethodPut, `{"token":"`+token+`"}`); code != http.StatusOK {
		t.Fatalf("save the token: %d %s", code, body)
	}

	code, data := callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"app.home.example.com","app":"jellyfin","wildcard":true}`, true, "")
	if code != http.StatusOK {
		t.Fatalf("add under a wildcard: %d %v", code, data)
	}
	domain := data["domains"].([]any)[0].(map[string]any)
	wildcards := data["wildcards"].([]any)
	if domain["wildcard"] != "home.example.com" || domain["challenge"] != "dns" || len(wildcards) != 1 || wildcards[0].(map[string]any)["host"] != "*.home.example.com" {
		t.Fatalf("the view: %v", data)
	}
	if code, _ := callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"example.com","app":"jellyfin","wildcard":true}`, true, ""); code != http.StatusBadRequest {
		t.Fatalf("*.com: %d", code)
	}
	// a name under a wildcard is checked by DNS: local-only by default; the dashboard's name takes its own certificate
	if domain["local_only"] != true {
		t.Fatalf("a name under a wildcard, local-only by default: %v", domain)
	}
	if code, _ := callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"box.home.example.com","dashboard":true,"wildcard":true}`, true, ""); code != http.StatusBadRequest {
		t.Fatalf("the dashboard's name under a wildcard: %d", code)
	}

	removeWildcard := func(parent string) int {
		req := httptest.NewRequest(http.MethodDelete, "/v1/domains/wildcards/"+parent, nil)
		rec := httptest.NewRecorder()
		ctx := echo.New().NewContext(req, rec)
		ctx.SetParamNames("parent")
		ctx.SetParamValues(parent)
		if err := DeleteDomainWildcard(ctx); err != nil {
			t.Fatal(err)
		}
		return rec.Code
	}
	if code := removeWildcard("home.example.com"); code != http.StatusConflict {
		t.Fatalf("remove a wildcard in use: %d", code)
	}
	if code, _ := callDomains(t, DeleteDomain, http.MethodDelete, "/v1/domains/app.home.example.com", "", true, "app.home.example.com"); code != http.StatusOK {
		t.Fatalf("remove the domain: %d", code)
	}
	if code := removeWildcard("home.example.com"); code != http.StatusOK {
		t.Fatalf("remove the wildcard: %d", code)
	}
	if code := removeWildcard("home.example.com"); code != http.StatusNotFound {
		t.Fatalf("remove it twice: %d", code)
	}
}

func TestDomainRoutesTakeTheLocalOnlySwitchAndTheDashboardsName(t *testing.T) {
	useDomains(t)

	code, data := callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"app.example.com","app":"jellyfin","local_only":true}`, true, "")
	domains, _ := data["domains"].([]any)
	if code != http.StatusOK || len(domains) != 1 || domains[0].(map[string]any)["local_only"] != true || domains[0].(map[string]any)["dashboard"] != false {
		t.Fatalf("add local-only: %d %v", code, data)
	}
	code, data = callDomains(t, PutDomainAccess, http.MethodPut, "/v1/domains/app.example.com/access", `{"local_only":false}`, false, "app.example.com")
	if domains, _ = data["domains"].([]any); code != http.StatusOK || domains[0].(map[string]any)["local_only"] != false {
		t.Fatalf("the switch off: %d %v", code, data)
	}

	code, data = callDomains(t, PostDomain, http.MethodPost, "/v1/domains", `{"host":"nas.example.com","dashboard":true}`, true, "")
	if domains, _ = data["domains"].([]any); code != http.StatusOK || len(domains) != 2 || domains[1].(map[string]any)["dashboard"] != true || domains[1].(map[string]any)["app"] != "" || data["dashboard_host"] != "nas.example.com" {
		t.Fatalf("add the dashboard's name: %d %v", code, data)
	}

	for _, c := range []struct {
		name    string
		handler echo.HandlerFunc
		method  string
		body    string
		host    string
		local   bool
		want    int
	}{
		{"a second name for the dashboard", PostDomain, http.MethodPost, `{"host":"box.example.com","dashboard":true}`, "", true, http.StatusConflict},
		{"the dashboard's name with an app", PostDomain, http.MethodPost, `{"host":"box.example.com","app":"jellyfin","dashboard":true}`, "", true, http.StatusBadRequest},
		{"an app given to the dashboard's name", PutDomain, http.MethodPut, `{"app":"jellyfin"}`, "nas.example.com", true, http.StatusBadRequest},
		{"the dashboard's name local-only from outside", PutDomainAccess, http.MethodPut, `{"local_only":true}`, "nas.example.com", false, http.StatusConflict},
		{"no local_only", PutDomainAccess, http.MethodPut, `{}`, "app.example.com", true, http.StatusBadRequest},
		{"an unknown domain", PutDomainAccess, http.MethodPut, `{"local_only":true}`, "tv.example.com", true, http.StatusNotFound},
	} {
		if code, _ := callDomains(t, c.handler, c.method, "/v1/domains", c.body, c.local, c.host); code != c.want {
			t.Errorf("%s: %d, want %d", c.name, code, c.want)
		}
	}
	if code, _ := callDomains(t, PutDomainAccess, http.MethodPut, "/v1/domains/nas.example.com/access", `{"local_only":true}`, true, "nas.example.com"); code != http.StatusOK {
		t.Fatalf("the dashboard's name local-only from home: %d", code)
	}
}
