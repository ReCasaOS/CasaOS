package v1

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/jwt"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/apiwidgets"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/widgethistory"
	"github.com/labstack/echo/v4"
	"golang.org/x/time/rate"
)

var historyQueries = rate.NewLimiter(rate.Limit(0.5), 12)
var historyReaders = make(chan struct{}, 2)
var seriesPattern = regexp.MustCompile("^[0-9a-f]{32}$")

// The Gateway refuses these routes to other accounts. Also check the role
// in the Core, for a valid access token sent directly to the Core's listener.
func WidgetOwner(next echo.HandlerFunc) echo.HandlerFunc {
	return func(ctx echo.Context) error {
		claims, ok := ctx.Get("user").(*jwt.Claims)
		if !ok || claims == nil || claims.ID <= 0 {
			return echo.ErrForbidden
		}
		id := strconv.Itoa(claims.ID)
		// The JWT middleware overwrites user_id for valid access tokens.
		// Require claims, so internal callers cannot inject an identity.

		role, gone, ok := fileaccess.AccountOf(config.CommonInfo.RuntimePath, id)
		if !ok {
			return echo.NewHTTPError(http.StatusServiceUnavailable, "account role unavailable")
		}
		if gone || role != "admin" {
			return echo.ErrForbidden
		}
		return next(ctx)
	}
}

func historyAnswer(ctx echo.Context, data any, err error) error {
	ctx.Response().Header().Set("Cache-Control", "no-store")
	if err == nil {
		return widgetAnswer(ctx, data, nil)
	}
	status, code := http.StatusServiceUnavailable, "storage_unavailable"
	switch {
	case errors.Is(err, apiwidgets.ErrNotFound), errors.Is(err, widgethistory.ErrNotFound):
		status, code = 404, "not_found"
	case errors.Is(err, widgethistory.ErrInvalid):
		status, code = 400, "invalid_request"
	case errors.Is(err, widgethistory.ErrStale):
		status, code = 412, "stale_revision"
	case errors.Is(err, widgethistory.ErrBinding), errors.Is(err, widgethistory.ErrQuota):
		status, code = 409, "quota_or_binding"
	}
	if status == 503 {
		ctx.Response().Header().Set("Retry-After", "30")
	}
	return ctx.JSON(status, model.Result{Success: status, Message: code, Data: map[string]string{"code": code}})
}

func GetWidgetHistoryCapabilities(ctx echo.Context) error {
	remaining, err := apiwidgets.Default.HistoryCapabilities()
	return historyAnswer(ctx, map[string]any{"version": 1, "ranges": []string{"1h", "24h", "7d"}, "kinds": []string{"gauge", "counter"}, "maxSeries": 4, "remaining": remaining, "native": false}, err)
}

func GetWidgetHistoryConfig(ctx echo.Context) error {
	c, tag, err := apiwidgets.Default.HistoryConfig(widgetID(ctx))
	if err == nil {
		ctx.Response().Header().Set("ETag", tag)
	}
	return historyAnswer(ctx, c, err)
}

func PutWidgetHistoryConfig(ctx echo.Context) error {
	return changeWidgetHistory(ctx, false)
}
func DeleteWidgetHistory(ctx echo.Context) error {
	return changeWidgetHistory(ctx, true)
}

func changeWidgetHistory(ctx echo.Context, remove bool) error {
	ctx.Response().Header().Set("Cache-Control", "no-store")
	tag := ctx.Request().Header.Get("If-Match")
	if tag == "" {
		return ctx.JSON(428, model.Result{Success: 428, Message: "precondition_required", Data: map[string]string{"code": "precondition_required"}})
	}
	var input widgethistory.PolicyInput
	if !remove {
		raw, err := io.ReadAll(http.MaxBytesReader(ctx.Response(), ctx.Request().Body, 8<<10))
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return ctx.JSON(413, model.Result{Success: 413, Message: "too_large", Data: map[string]string{"code": "too_large"}})
		}
		if err != nil {
			return historyAnswer(ctx, nil, widgethistory.ErrInvalid)
		}
		input, err = apiwidgets.DecodeHistoryPolicy(raw)
		if err != nil {
			return historyAnswer(ctx, nil, err)
		}
	}
	c, next, err := apiwidgets.Default.ConfigureHistory(widgetID(ctx), tag, input, remove)
	if err == nil {
		ctx.Response().Header().Set("ETag", next)
	}
	return historyAnswer(ctx, c, err)
}

func GetWidgetHistory(ctx echo.Context) error {
	ctx.Response().Header().Set("Cache-Control", "no-store")
	if len(ctx.Request().URL.RawQuery) > 512 {
		return historyAnswer(ctx, nil, widgethistory.ErrInvalid)
	}
	for k, v := range ctx.QueryParams() {
		if !slices.Contains([]string{"series", "range", "maxPoints"}, k) || len(v) != 1 {
			return historyAnswer(ctx, nil, widgethistory.ErrInvalid)
		}
	}
	ids := strings.Split(ctx.QueryParam("series"), ",")
	if len(ids) > 4 {
		return historyAnswer(ctx, nil, widgethistory.ErrInvalid)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !seriesPattern.MatchString(id) || seen[id] {
			return historyAnswer(ctx, nil, widgethistory.ErrInvalid)
		}
		seen[id] = true
	}
	period := ctx.QueryParam("range")
	if !slices.Contains([]string{"1h", "24h", "7d"}, period) {
		return historyAnswer(ctx, nil, widgethistory.ErrInvalid)
	}
	points := 144
	if s := ctx.QueryParam("maxPoints"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 12 || n > 360 {
			return historyAnswer(ctx, nil, widgethistory.ErrInvalid)
		}
		points = n
	}
	limited := func() error {
		ctx.Response().Header().Set("Retry-After", "2")
		return ctx.JSON(429, model.Result{Success: 429, Message: "limited", Data: map[string]string{"code": "limited"}})
	}
	if !historyQueries.Allow() {
		return limited()
	}
	select {
	case historyReaders <- struct{}{}:
		defer func() { <-historyReaders }()
	default:
		return limited()
	}
	for {
		data, err := apiwidgets.Default.QueryHistory(widgetID(ctx), ids, period, points)
		if err != nil {
			return historyAnswer(ctx, nil, err)
		}
		raw, err := json.Marshal(data)
		if err != nil {
			return historyAnswer(ctx, nil, err)
		}
		if len(raw) < (256<<10)-256 {
			return historyAnswer(ctx, data, nil)
		}
		if points <= 12 {
			return historyAnswer(ctx, nil, widgethistory.ErrUnavailable)
		}
		points = max(12, points/2)
	}
}
