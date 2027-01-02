package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/jwt"
	"github.com/ReCasaOS/CasaOS/pkg/apiwidgets"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/labstack/echo/v4"
)

func TestHistoryOwner(t *testing.T) {
	original := fileaccess.AccountOf
	t.Cleanup(func() { fileaccess.AccountOf = original })
	for _, tc := range []struct {
		name, role  string
		claims      bool
		gone, known bool
		code        int
	}{
		{"owner", "admin", true, false, true, 200},
		{"user", "user", true, false, true, 403},
		{"gone", "admin", true, true, true, 403},
		{"unknown", "", true, false, false, 503},
		{"spoofed header", "admin", false, false, true, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fileaccess.AccountOf = func(_, id string) (string, bool, bool) {
				if id != "7" {
					t.Fatalf("untrusted id %q", id)
				}
				return tc.role, tc.gone, tc.known
			}
			e := echo.New()
			e.GET("/", func(c echo.Context) error { return c.NoContent(200) }, func(next echo.HandlerFunc) echo.HandlerFunc {
				return func(c echo.Context) error {
					if tc.claims {
						c.Set("user", &jwt.Claims{ID: 7})
					}
					return WidgetOwner(next)(c)
				}
			})
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("user_id", "1")
			w := httptest.NewRecorder()
			e.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("got %d want %d", w.Code, tc.code)
			}
		})
	}
}

func TestWidgetHistoryConfigAPI(t *testing.T) {
	h := useWidgetsFixture(t)
	epoch := filepath.Join(h.Root, "var/lib/casaos/stats/widget-history-restore-epoch")
	if err := os.MkdirAll(filepath.Dir(epoch), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(epoch, []byte("0123456789abcdef0123456789abcdef\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.StartHistory(h.Root)
	t.Cleanup(h.StopHistory)
	got := callWidgets(t, PostAPIWidget, http.MethodPost, "", widgetChange(t, "https://192.0.2.1", widgetSecret, func(recipe map[string]any) {
		recipe["rows"] = []any{map[string]any{"label": "N", "value": "/n", "format": "number"}}
	}))
	if got.code != 200 {
		t.Fatal(got)
	}
	var view apiwidgets.View
	if err := json.Unmarshal(got.data, &view); err != nil {
		t.Fatal(err)
	}
	routes := echo.New()
	routes.GET("/:id", GetWidgetHistoryConfig)
	routes.PUT("/:id", PutWidgetHistoryConfig)
	routes.DELETE("/:id", DeleteWidgetHistory)
	call := func(method, path, tag, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if tag != "" {
			r.Header.Set("If-Match", tag)
		}
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, r)
		return w
	}
	path := "/" + view.ID
	initial := call("GET", path, "", "")
	if initial.Code != 200 || initial.Header().Get("ETag") == "" || strings.Contains(initial.Body.String(), widgetSecret) {
		t.Fatal(initial.Body.String())
	}
	var reply struct {
		Data apiwidgets.HistoryConfig `json:"data"`
	}
	if err := json.Unmarshal(initial.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	body := `{"state":"paused","intervalSec":300,"retentionDays":7,"selection":[{"fieldRef":"` + reply.Data.Candidates[0].FieldRef + `","kind":"gauge"}]}`
	if r := call("PUT", path, "", body); r.Code != 428 {
		t.Fatal(r.Code)
	}
	changed := call("PUT", path, initial.Header().Get("ETag"), body)
	if changed.Code != 200 || changed.Header().Get("ETag") == initial.Header().Get("ETag") {
		t.Fatal(changed.Body.String())
	}
	if r := call("PUT", path, initial.Header().Get("ETag"), body); r.Code != 412 {
		t.Fatal(r.Code)
	}
	if r := call("DELETE", path, changed.Header().Get("ETag"), ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"state":"off"`) {
		t.Fatal(r.Body.String())
	}
}

func TestHistoryQueryValidation(t *testing.T) {
	e := echo.New()
	e.GET("/:id", GetWidgetHistory)
	for _, q := range []string{"", "?range=30d&series=bad", "?series=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&range=1h&maxPoints=361", "?series=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&range=1h&range=24h"} {
		r := httptest.NewRequest("GET", "/ab12cd34"+q, nil)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("%s: %d", q, w.Code)
		}
	}
}
