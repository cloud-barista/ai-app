package rest

import (
	"fmt"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/config"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// anyHostPaths answer under any Host: a health check may use a name this
// server was not told about, and readiness gives nothing away.
var anyHostPaths = []string{BasePath + "/readyz", enginePrefix + "/readyz"}

// guardBrowser refuses what a page of another site can make a browser send
// here. A request that changes state must not come from another origin. With
// authentication off, the Host must also be one that no other site can have
// (see hostAllowed), or a page whose name was re-pointed at this address would
// count as the same origin and read everything. With a token required that
// page has no token to send, so any Host is answered.
//
// Clients that are not browsers send neither Origin nor Sec-Fetch-Site and are
// not affected by the origin check.
func guardBrowser(cfg *config.Config) echo.MiddlewareFunc {
	origins := http.NewCrossOriginProtection()
	allowed := cfg.Server.AllowedHosts
	checkHost := cfg.Auth.Token == ""

	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			r := c.Request()
			if checkHost && !hostAllowed(r.Host, allowed) && !slices.Contains(anyHostPaths, echo.GetPath(r)) {
				return refuse(c, fmt.Sprintf("Host %q is not answered while authentication is off: "+
					"set AIAPP_AUTH_TOKEN, or add the host name to AIAPP_ALLOWED_HOSTS", r.Host))
			}
			if origins.Check(r) == nil {
				return next(c)
			}
			if r.Header.Get("Sec-Fetch-Site") != "" {
				return refuse(c, "Request from a page of another site refused: "+
					"open the console at the address of this server")
			}
			if originListed(r, allowed) {
				return next(c)
			}
			return refuse(c, fmt.Sprintf("Request from origin %q to host %q refused as cross-origin: "+
				"if a proxy in front changes the Host header, add the host name of the origin to AIAPP_ALLOWED_HOSTS",
				r.Header.Get(echo.HeaderOrigin), r.Host))
		}
	}
}

func refuse(c echo.Context, message string) error {
	r := c.Request()
	log.Warn().Str("method", r.Method).Str("path", r.URL.Path).Str("host", r.Host).
		Str("origin", r.Header.Get(echo.HeaderOrigin)).Str("remote", r.RemoteAddr).Msg(message)
	return c.JSON(http.StatusForbidden, model.SimpleMsg{Message: message})
}

// hostAllowed reports whether a Host header names this server in a way no
// other site can: an IP address, localhost, a name without a dot such as a
// compose service, host.docker.internal, or a name in allowed. A request
// without a Host does not come from a browser.
func hostAllowed(host string, allowed []string) bool {
	if host == "" {
		return true
	}
	name := strings.ToLower((&url.URL{Host: host}).Hostname())
	if _, err := netip.ParseAddr(name); err == nil {
		return true
	}
	if !strings.Contains(name, ".") {
		return name != ""
	}
	name = strings.TrimSuffix(name, ".")
	return name == "localhost" || strings.HasSuffix(name, ".localhost") || name == "host.docker.internal" ||
		slices.Contains(allowed, name)
}

// originListed reports whether the Origin of r is on a host in allowed.
func originListed(r *http.Request, allowed []string) bool {
	origin, err := url.Parse(r.Header.Get(echo.HeaderOrigin))
	if err != nil {
		return false
	}
	return slices.Contains(allowed, strings.TrimSuffix(strings.ToLower(origin.Hostname()), "."))
}

// isJSON reports whether r declares a JSON body. A page of another site cannot
// declare one without asking this server first.
func isJSON(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get(echo.HeaderContentType))
	return err == nil && mediaType == echo.MIMEApplicationJSON
}
