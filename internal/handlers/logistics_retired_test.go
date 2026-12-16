package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// The desk's records moved to iag-logistics-service; fleet's old paths say so.
func TestRetiredLogisticsRoutesAnswerGone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterRetiredLogisticsRoutes(r.Group("/api"))
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/shipments"}, {"POST", "/api/shipments"}, {"PATCH", "/api/shipments/abc"},
		{"GET", "/api/carriers"}, {"DELETE", "/api/lane-rates/x"}, {"GET", "/api/named-routes/search"},
		{"PUT", "/api/record-notes/1"}, {"GET", "/api/shipment-documents"},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != http.StatusGone || !strings.Contains(w.Body.String(), "/api/v1/logistics") {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}
