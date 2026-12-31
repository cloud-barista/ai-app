package rest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// maxRequestBody bounds the body of every request but an application upload,
// which has a bound of its own. It is the bound the MCP SDK puts on a tool
// call, so a deployment request fits over both or over neither.
const maxRequestBody = 4 << 20

// uploadPath is the route of the application upload.
const uploadPath = BasePath + "/apps"

// LimitBody reads the body before the handler and answers 413 when it is over
// maxRequestBody, whether or not the request said its length. Reading it here
// gives every handler and proxy behind the same answer.
func LimitBody(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		r := c.Request()
		if r.Body == nil || r.Body == http.NoBody || (r.Method == http.MethodPost && c.Path() == uploadPath) {
			return next(c)
		}
		if r.ContentLength > maxRequestBody {
			return bodyTooLarge(c, maxRequestBody)
		}
		body, err := io.ReadAll(http.MaxBytesReader(c.Response(), r.Body, maxRequestBody))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				return bodyTooLarge(c, maxRequestBody)
			}
			return c.JSON(http.StatusBadRequest, model.SimpleMsg{Message: "Request body could not be read"})
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.TransferEncoding = nil
		return next(c)
	}
}

func bodyTooLarge(c echo.Context, limit int) error {
	return c.JSON(http.StatusRequestEntityTooLarge,
		model.SimpleMsg{Message: fmt.Sprintf("the request body must be at most %d bytes", limit)})
}
