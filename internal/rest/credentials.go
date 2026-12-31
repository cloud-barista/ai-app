package rest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/labstack/echo/v4"
	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/openbao"
)

// SecretStore is where the credentials are kept. An openbao.Client is one.
type SecretStore interface {
	ReadKV(ctx context.Context, path string) (openbao.Secret, error)
	WriteKV(ctx context.Context, path string, values map[string]string) (time.Time, error)
	DeleteKV(ctx context.Context, path string) error
}

// credentialFieldMax bounds the user name and the token of a credential.
const credentialFieldMax = 1024

// secretsUnset is the answer of every credential route when no OpenBao is
// configured.
const secretsUnset = "Credentials are not available: set AIAPP_VAULT_ADDR to the OpenBao that keeps them"

// keyStoreUnopened is their answer when an OpenBao is configured and the key
// store could not be opened. The reason is in the log of the server only: it
// names paths of the host.
const keyStoreUnopened = "Credentials are not available: the OpenBao key store (AIAPP_VAULT_KEY_DIR) " +
	"could not be opened; see the server log"

// noSecrets answers a credential route that has no secret store.
func (h *Handler) noSecrets(c echo.Context) error {
	msg := secretsUnset
	if h.keyStoreFailed {
		msg = keyStoreUnopened
	}
	return c.JSON(http.StatusServiceUnavailable, model.SimpleMsg{Message: msg})
}

// secretStoreFailure maps a failure of the secret store to a status and a
// message. The message says what is wrong in general; the error itself, which
// may name the address of OpenBao or a path of the host, goes to the log only.
func secretStoreFailure(c echo.Context, err error) error {
	log.Warn().Err(err).Str("method", c.Request().Method).Str("route", c.Path()).Msg("OpenBao failed a credential request")
	for _, reason := range []error{openbao.ErrUnavailable, openbao.ErrSealed, openbao.ErrDenied, openbao.ErrForeign, openbao.ErrClosed} {
		if errors.Is(err, reason) {
			return c.JSON(http.StatusServiceUnavailable, model.SimpleMsg{Message: reason.Error()})
		}
	}
	return c.JSON(http.StatusBadGateway, model.SimpleMsg{Message: "OpenBao failed; see the server log"})
}

// RestPutDockerHubCredential godoc
// @ID PutDockerHubCredential
// @Summary Register the Docker Hub account of the catalog sync
// @Description Store the Docker Hub user name and personal access token the catalog sync logs in with, in place of any registered before. Docker Hub gives an anonymous caller the first 100 repositories of the ai namespace only; logged in, the sync lists every Docker Model Runner model. The account is kept in the OpenBao AI-App runs (AIAPP_VAULT_ADDR), which AI-App initializes and unseals itself, and is used from the next run of the sync: POST /catalog/sync starts one. The token is never returned by any route. AI-App does not check the account against Docker Hub here: a refused login is reported in the log and in sources[].incomplete of GET /catalog/sync, and the sync then lists anonymously, marking nothing stale. Send this over a connection nobody else can read: the body carries the token.
// @Tags [Credential] Credentials
// @Accept json
// @Produce json
// @Param credential body model.DockerHubCredential true "Docker Hub user name and personal access token"
// @Success 200 {object} model.CredentialStatus "Registered"
// @Failure 400 {object} model.SimpleMsg "The body is malformed, or the user name or the token is empty, too long or holds a space or a control character"
// @Failure 502 {object} model.SimpleMsg "OpenBao answered with an error"
// @Failure 503 {object} model.SimpleMsg "No OpenBao is configured, or it does not answer or could not be unsealed"
// @Security BearerAuth
// @Router /credentials/dockerhub [put]
func (h *Handler) RestPutDockerHubCredential(c echo.Context) error {
	if h.secrets == nil {
		return h.noSecrets(c)
	}
	var req model.DockerHubCredential
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, model.SimpleMsg{Message: malformedBody})
	}
	req.Username = strings.TrimSpace(req.Username)
	req.Token = strings.TrimSpace(req.Token)
	for _, field := range []struct{ name, value string }{{"username", req.Username}, {"token", req.Token}} {
		if msg := credentialFieldProblem(field.value); msg != "" {
			return c.JSON(http.StatusBadRequest, model.SimpleMsg{Message: field.name + " " + msg})
		}
	}

	storedAt, err := h.secrets.WriteKV(c.Request().Context(), openbao.DockerHubPath,
		map[string]string{"username": req.Username, "token": req.Token})
	if err != nil {
		return secretStoreFailure(c, err)
	}
	// Answered from what was just stored: reading it back could fail, or
	// give another caller's account, after this one was stored.
	status := model.CredentialStatus{Registered: true, Username: req.Username}
	if !storedAt.IsZero() {
		status.UpdatedAt = &storedAt
	}
	return c.JSON(http.StatusOK, status)
}

// credentialFieldProblem says what is wrong with one field of a credential,
// or "" when nothing is.
func credentialFieldProblem(value string) string {
	switch {
	case value == "":
		return "is required"
	case len(value) > credentialFieldMax:
		return "is too long"
	case strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
		return "must not hold a space or a control character"
	}
	return ""
}

// RestGetDockerHubCredential godoc
// @ID GetDockerHubCredential
// @Summary Tell whether a Docker Hub account is registered
// @Description Report whether the catalog sync has a Docker Hub account to log in with, and when one is registered its user name and when it was registered. The token is not returned. registered false means the sync lists Docker Model Runner models anonymously, which Docker Hub stops at 100 repositories.
// @Tags [Credential] Credentials
// @Produce json
// @Success 200 {object} model.CredentialStatus "Whether an account is registered"
// @Failure 502 {object} model.SimpleMsg "OpenBao answered with an error"
// @Failure 503 {object} model.SimpleMsg "No OpenBao is configured, or it does not answer or could not be unsealed"
// @Security BearerAuth
// @Router /credentials/dockerhub [get]
func (h *Handler) RestGetDockerHubCredential(c echo.Context) error {
	if h.secrets == nil {
		return h.noSecrets(c)
	}
	return h.dockerHubCredentialStatus(c)
}

func (h *Handler) dockerHubCredentialStatus(c echo.Context) error {
	secret, err := h.secrets.ReadKV(c.Request().Context(), openbao.DockerHubPath)
	if errors.Is(err, openbao.ErrNotFound) {
		return c.JSON(http.StatusOK, model.CredentialStatus{})
	}
	if err != nil {
		return secretStoreFailure(c, err)
	}
	status := model.CredentialStatus{Registered: true, Username: secret.Values["username"]}
	if !secret.UpdatedAt.IsZero() {
		status.UpdatedAt = &secret.UpdatedAt
	}
	return c.JSON(http.StatusOK, status)
}

// RestDeleteDockerHubCredential godoc
// @ID DeleteDockerHubCredential
// @Summary Remove the Docker Hub account of the catalog sync
// @Description Delete the registered Docker Hub account. From its next run the catalog sync lists Docker Model Runner models anonymously, which Docker Hub stops at 100 repositories; the models beyond those stay in the catalog and are marked stale.
// @Tags [Credential] Credentials
// @Produce json
// @Success 200 {object} model.SimpleMsg "Removed"
// @Failure 404 {object} model.SimpleMsg "No account is registered"
// @Failure 502 {object} model.SimpleMsg "OpenBao answered with an error"
// @Failure 503 {object} model.SimpleMsg "No OpenBao is configured, or it does not answer or could not be unsealed"
// @Security BearerAuth
// @Router /credentials/dockerhub [delete]
func (h *Handler) RestDeleteDockerHubCredential(c echo.Context) error {
	if h.secrets == nil {
		return h.noSecrets(c)
	}
	err := h.secrets.DeleteKV(c.Request().Context(), openbao.DockerHubPath)
	if errors.Is(err, openbao.ErrNotFound) {
		return c.JSON(http.StatusNotFound, model.SimpleMsg{Message: "No Docker Hub account is registered"})
	}
	if err != nil {
		return secretStoreFailure(c, err)
	}
	return c.JSON(http.StatusOK, model.SimpleMsg{Message: "The Docker Hub account was removed"})
}
