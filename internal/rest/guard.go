package rest

import (
	"mime"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/ish-hcc/ai-agent-proto/internal/browserguard"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// GuardBrowser refuses requests a web page of another site makes through a
// browser; see browserguard.Guard. An empty token means authentication is off.
// The paths in anyHost answer under any Host, in addition to BasePath/readyz.
func GuardBrowser(token string, allowedHosts []string, anyHost ...string) echo.MiddlewareFunc {
	guard := browserguard.New(browserguard.Options{
		Token: token, TokenEnv: "AIAPP_AUTH_TOKEN", AllowedHosts: allowedHosts,
		AnyHostPaths: append([]string{BasePath + "/readyz"}, anyHost...),
	})
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if reason := guard.Check(c.Request()); reason != "" {
				return c.JSON(http.StatusForbidden, model.SimpleMsg{Message: reason})
			}
			return next(c)
		}
	}
}

// isJSON reports whether r declares a JSON body. A page of another site cannot
// declare one without asking this server first.
func isJSON(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get(echo.HeaderContentType))
	return err == nil && mediaType == echo.MIMEApplicationJSON
}
