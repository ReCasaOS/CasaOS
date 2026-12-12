package v1

import (
	"errors"
	"net/http"

	"github.com/ReCasaOS/CasaOS/pkg/share"
	"github.com/labstack/echo/v4"
)

// Domains is the owner's domains the routes answer for; tests replace it.
var Domains = share.DefaultDomains

// localHeader is set to "1" by the Gateway on a request from a local address (its rule, the one that closes
// the dashboard to the internet); it never passes on what a client sent.
const localHeader = "X-Casaos-Local"

func callerLocal(ctx echo.Context) bool { return ctx.Request().Header.Get(localHeader) == "1" }

// GetDomains answers the owner's domains, the state of each certificate, and whether the dashboard is closed to
// the internet.
//
// @Summary domains: the owner's domains
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains [get]
func GetDomains(ctx echo.Context) error {
	v, err := Domains.View(callerLocal(ctx))
	if err != nil {
		return domainFail(ctx, err)
	}
	return ok(ctx, v)
}

func domainsAnswer(ctx echo.Context, err error) error {
	if err != nil {
		return domainFail(ctx, err)
	}
	return GetDomains(ctx)
}

// PostDomain points a domain at an installed app: {host, app, port, challenge, wildcard, local_only, dashboard}; port
// "" is the app's web port, challenge "" or "http" is port 80, "dns" a TXT record through the saved Cloudflare token.
// wildcard true serves it by one certificate for every name under its parent, checked through Cloudflare.
// local_only left out is on for "dns", off for port 80; dashboard true makes it the dashboard's own name, no app.
//
// @Summary domains: add a domain
// @Accept application/json
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains [post]
func PostDomain(ctx echo.Context) error {
	var body struct {
		Host      string `json:"host"`
		App       string `json:"app"`
		Port      string `json:"port"`
		Challenge string `json:"challenge"`
		Wildcard  bool   `json:"wildcard"`
		LocalOnly *bool  `json:"local_only"`
		Dashboard bool   `json:"dashboard"`
	}
	if err := ctx.Bind(&body); err != nil {
		return bad(ctx, err)
	}
	c, cancel := detached(ctx)
	defer cancel()
	sw := share.DomainSwitches{LocalOnly: body.LocalOnly, Dashboard: body.Dashboard}
	if body.Wildcard {
		return domainsAnswer(ctx, Domains.AddUnderWildcard(c, body.Host, body.App, body.Port, callerLocal(ctx), ctx.Request().Host, sw))
	}
	return domainsAnswer(ctx, Domains.Add(c, body.Host, body.App, body.Port, body.Challenge, callerLocal(ctx), ctx.Request().Host, sw))
}

// DeleteDomainWildcard forgets the certificate of *.<parent>; refused while a domain is served by it.
//
// @Summary domains: remove a wildcard certificate
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/wildcards/{parent} [delete]
func DeleteDomainWildcard(ctx echo.Context) error {
	c, cancel := detached(ctx)
	defer cancel()
	return domainsAnswer(ctx, Domains.RemoveWildcard(c, ctx.Param("parent")))
}

// PutDomainAccess has a domain answer local and VPN callers only, or everyone: {local_only}. Making the dashboard's
// own name local-only is refused to a caller who is not local.
//
// @Summary domains: a domain on the local network and VPN only
// @Accept application/json
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/{host}/access [put]
func PutDomainAccess(ctx echo.Context) error {
	var body struct {
		LocalOnly *bool `json:"local_only"`
	}
	if err := ctx.Bind(&body); err != nil || body.LocalOnly == nil {
		return domainFail(ctx, share.ErrGatewaySaid{Message: "local_only is required, true or false"})
	}
	c, cancel := detached(ctx)
	defer cancel()
	return domainsAnswer(ctx, Domains.SetLocalOnly(c, ctx.Param("host"), *body.LocalOnly, callerLocal(ctx)))
}

// PutDomain points a domain at another app or port: {app, port, challenge}; no challenge keeps the one it has. The
// dashboard's own name is sent no app nor port.
//
// @Summary domains: change a domain's app
// @Accept application/json
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/{host} [put]
func PutDomain(ctx echo.Context) error {
	var body struct {
		App       string  `json:"app"`
		Port      string  `json:"port"`
		Challenge *string `json:"challenge"`
	}
	if err := ctx.Bind(&body); err != nil {
		return bad(ctx, err)
	}
	c, cancel := detached(ctx)
	defer cancel()
	return domainsAnswer(ctx, Domains.Edit(c, ctx.Param("host"), body.App, body.Port, body.Challenge))
}

// DeleteDomain removes a domain and its certificates.
//
// @Summary domains: remove a domain
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/{host} [delete]
func DeleteDomain(ctx echo.Context) error {
	c, cancel := detached(ctx)
	defer cancel()
	return domainsAnswer(ctx, Domains.Remove(c, ctx.Param("host")))
}

// PutDomainCertificate serves the owner's own certificate for a domain: {certificate, key}, PEM.
//
// @Summary domains: import a certificate for a domain
// @Accept application/json
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/{host}/certificate [put]
func PutDomainCertificate(ctx echo.Context) error {
	var body struct {
		Certificate string `json:"certificate"`
		Key         string `json:"key"`
	}
	if err := ctx.Bind(&body); err != nil { // its text may quote the body: not sent back
		return domainFail(ctx, share.ErrGatewaySaid{Message: "a certificate and its private key are required, as PEM text"})
	}
	c, cancel := detached(ctx)
	defer cancel()
	return domainsAnswer(ctx, Domains.Import(c, ctx.Param("host"), body.Certificate, body.Key))
}

// DeleteDomainCertificate goes back to Let's Encrypt for a domain.
//
// @Summary domains: back to Let's Encrypt
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/{host}/certificate [delete]
func DeleteDomainCertificate(ctx echo.Context) error {
	c, cancel := detached(ctx)
	defer cancel()
	return domainsAnswer(ctx, Domains.UseLetsEncrypt(c, ctx.Param("host")))
}

// PostDomainRetry asks Let's Encrypt again for a domain, no sooner than 15 minutes after the last time.
//
// @Summary domains: try again
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/{host}/retry [post]
func PostDomainRetry(ctx echo.Context) error {
	return domainsAnswer(ctx, Domains.Retry(ctx.Param("host")))
}

// PutDomainsAccess keeps the dashboard open to the internet, or closes it to all but the local network and VPNs:
// {dashboard_public}. Closing it is refused to a caller who is not local.
//
// @Summary domains: the dashboard from the internet
// @Accept application/json
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/access [put]
func PutDomainsAccess(ctx echo.Context) error {
	var body struct {
		DashboardPublic *bool `json:"dashboard_public"`
	}
	if err := ctx.Bind(&body); err != nil || body.DashboardPublic == nil {
		return domainFail(ctx, share.ErrGatewaySaid{Message: "dashboard_public is required, true or false"})
	}
	c, cancel := detached(ctx)
	defer cancel()
	return domainsAnswer(ctx, Domains.SetDashboardPublic(c, *body.DashboardPublic, callerLocal(ctx)))
}

// GetDomainsCloudflare says whether a Cloudflare token is saved, and the zones it saw: never the token.
//
// @Summary domains: the Cloudflare token, without it
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/dns/cloudflare [get]
func GetDomainsCloudflare(ctx echo.Context) error {
	return ok(ctx, Domains.CloudflareView())
}

// PutDomainsCloudflare saves a Cloudflare API token, once Cloudflare showed it sees a zone: {token}. It is never
// answered back.
//
// @Summary domains: save the Cloudflare token
// @Accept application/json
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/dns/cloudflare [put]
func PutDomainsCloudflare(ctx echo.Context) error {
	var body struct {
		Token string `json:"token"`
	}
	if err := ctx.Bind(&body); err != nil { // its text may quote the body: not sent back
		return domainFail(ctx, share.ErrCloudflare{Message: "the token is required, as {\"token\": \"...\"}"})
	}
	c, cancel := detached(ctx)
	defer cancel()
	return domainsAnswer(ctx, Domains.SetCloudflareToken(c, body.Token))
}

// DeleteDomainsCloudflare forgets the Cloudflare token; refused while a domain is checked through it.
//
// @Summary domains: remove the Cloudflare token
// @Produce application/json
// @Tags domains
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /domains/dns/cloudflare [delete]
func DeleteDomainsCloudflare(ctx echo.Context) error {
	return domainsAnswer(ctx, Domains.RemoveCloudflareToken())
}

func domainFail(ctx echo.Context, err error) error {
	status := http.StatusInternalServerError
	var said share.ErrGatewaySaid
	var cf share.ErrCloudflare
	switch {
	case errors.Is(err, share.ErrBadDomain), errors.Is(err, share.ErrPortNotPublished), errors.Is(err, share.ErrNoPort),
		errors.Is(err, share.ErrTooManyDomains), errors.As(err, &said), errors.Is(err, share.ErrBadChallenge),
		errors.Is(err, share.ErrNoDNSToken), errors.As(err, &cf), errors.Is(err, share.ErrBadWildcard), errors.Is(err, share.ErrDashboardNoApp),
		errors.Is(err, share.ErrDashboardWildcard):
		status = http.StatusBadRequest
	case errors.Is(err, share.ErrNoDomain), errors.Is(err, share.ErrUnknownApp), errors.Is(err, share.ErrNoWildcard):
		status = http.StatusNotFound
	case errors.Is(err, share.ErrDomainExists), errors.Is(err, share.ErrDomainShared), errors.Is(err, share.ErrDomainDashboard),
		errors.Is(err, share.ErrNameWasDashboard), errors.Is(err, share.ErrNameWasApp), errors.Is(err, share.ErrDashboardHasName),
		errors.Is(err, share.ErrNotLocal), errors.Is(err, share.ErrDNSInUse), errors.Is(err, share.ErrWildcardInUse), errors.Is(err, share.ErrWildcardByDNS):
		status = http.StatusConflict
	case errors.Is(err, share.ErrGatewayNoDomains), errors.Is(err, share.ErrGatewayNoWildcard), errors.Is(err, share.ErrGatewayNoSwitches):
		status = http.StatusServiceUnavailable
	}
	return fail(ctx, status, err)
}
