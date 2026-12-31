// Package browserguard refuses what a web page of another site can make a
// browser send to one of the services here. The AI-App service, the automation
// engine and the partner services share it.
package browserguard

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// Options say what a service answers to.
type Options struct {
	// Token is the bearer token the service requires. Empty means its
	// authentication is off, which turns the Host check on.
	Token string
	// TokenEnv names the variable Token is set with, for the refusal.
	TokenEnv string
	// AllowedHosts are the names of AIAPP_ALLOWED_HOSTS, in lower case.
	AllowedHosts []string
	// AnyHostPaths answer under any Host: a health check may use a name the
	// service was not told about, and readiness gives nothing away.
	AnyHostPaths []string
}

// Guard decides which requests to refuse. A request that changes state must
// not come from another origin. With authentication off, the Host must also be
// one that no other site can have (see hostAllowed), or a page whose name was
// re-pointed at this address would count as the same origin and read
// everything. With a token required that page has no token to send, so any Host
// is answered.
//
// Clients that are not browsers send neither Origin nor Sec-Fetch-Site and are
// not affected by the origin check.
type Guard struct {
	opts    Options
	origins *http.CrossOriginProtection
}

// New builds the guard of a service.
func New(opts Options) *Guard {
	return &Guard{opts: opts, origins: http.NewCrossOriginProtection()}
}

// Check returns why r is refused, for the caller to read, or "" when it is
// not. A refusal is logged and answered with 403.
func (g *Guard) Check(r *http.Request) string {
	reason := g.refusal(r)
	if reason != "" {
		log.Warn().Str("method", r.Method).Str("path", r.URL.Path).Str("host", r.Host).
			Str("origin", r.Header.Get("Origin")).Str("remote", r.RemoteAddr).Msg(reason)
	}
	return reason
}

func (g *Guard) refusal(r *http.Request) string {
	// A path with an encoding of its own is not one of these.
	anyHost := r.URL.RawPath == "" && slices.Contains(g.opts.AnyHostPaths, r.URL.Path)
	if g.opts.Token == "" && !anyHost && !hostAllowed(r.Host, g.opts.AllowedHosts) {
		return fmt.Sprintf("Host %q is not answered while authentication is off: "+
			"set %s, or add the host name to AIAPP_ALLOWED_HOSTS", r.Host, g.opts.TokenEnv)
	}
	if g.origins.Check(r) == nil {
		return ""
	}
	if r.Header.Get("Sec-Fetch-Site") != "" {
		return "Request from a page of another site refused: open the console at the address of this server"
	}
	if originListed(r, g.opts.AllowedHosts) {
		return ""
	}
	return fmt.Sprintf("Request from origin %q to host %q refused as cross-origin: "+
		"if a proxy in front changes the Host header, add the host name of the origin to AIAPP_ALLOWED_HOSTS",
		r.Header.Get("Origin"), r.Host)
}

// Handler answers 403 to what Check refuses and hands the rest to next.
func (g *Guard) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reason := g.Check(r); reason != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(model.SimpleMsg{Message: reason})
			return
		}
		next.ServeHTTP(w, r)
	})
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
	origin, err := url.Parse(r.Header.Get("Origin"))
	if err != nil {
		return false
	}
	return slices.Contains(allowed, strings.TrimSuffix(strings.ToLower(origin.Hostname()), "."))
}
