package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

// getStatusBody is the decoded answer of GET /api/status with deps wired.
func getStatusBody(t *testing.T, deps *StatusRouteDeps) map[string]any {
	t.Helper()
	r := chi.NewRouter()
	StatusRoute(r, deps)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/status = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	return body
}

// TestStatusCarriesTheYouTubeHelper pins youtubeHelper, which the dashboard
// derives its warning from: tokens and signatures, each with its keys as the
// dashboard reads them, and none of the optional ones while there is nothing
// to say. With nothing wired the field is absent rather than "all is well",
// because the dashboard reads an absent one as no opinion.
//
// Mutants: the field not added; sent although nothing is wired; the two
// states swapped; a time sent as the zero time.
func TestStatusCarriesTheYouTubeHelper(t *testing.T) {
	if got, ok := getStatusBody(t, &StatusRouteDeps{})["youtubeHelper"]; ok {
		t.Errorf("youtubeHelper = %v with nothing wired, want no such field", got)
	}

	since := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	got := getStatusBody(t, &StatusRouteDeps{GetYouTubeHelper: func() ythelper.Status {
		return ythelper.Status{Tokens: ythelper.State{
			Failing: true, Reason: "no answer", Since: since, NextCheck: since.Add(5 * time.Minute),
		}}
	}})["youtubeHelper"]
	want := map[string]any{
		"tokens": map[string]any{
			"failing": true, "reason": "no answer",
			"since": "2026-12-29T12:00:00Z", "nextCheck": "2026-12-29T12:05:00Z",
		},
		"signatures": map[string]any{"failing": false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("youtubeHelper = %v, want %v", got, want)
	}
}
