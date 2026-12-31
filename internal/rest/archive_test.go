package rest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/ish-hcc/ai-agent-proto/internal/archive"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

func TestGetArchiveRunTellsMissingFromUnreadable(t *testing.T) {
	dir := t.TempDir()
	store, err := archive.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(context.Background(), model.ArchiveRecord{RunID: "run-1"}); err != nil {
		t.Fatal(err)
	}
	h := &Handler{archive: store}
	get := func(id string) int {
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
		c.SetParamNames("runId")
		c.SetParamValues(id)
		if err := h.RestGetArchiveRun(c); err != nil {
			t.Fatal(err)
		}
		return rec.Code
	}
	if got := get("run-1"); got != http.StatusOK {
		t.Errorf("archived run = %d, want 200", got)
	}
	if got := get("run-2"); got != http.StatusNotFound {
		t.Errorf("missing run = %d, want 404", got)
	}

	file := filepath.Join(dir, "runs.jsonl")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := get("run-1"); got != http.StatusInternalServerError {
		t.Errorf("unreadable archive = %d, want 500", got)
	}
}
