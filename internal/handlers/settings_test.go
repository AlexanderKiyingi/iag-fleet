package handlers

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/settings"

	"github.com/iag/fleet-tool/backend/internal/config"
)

// Every variable the service reads is either listed on IAG Admin's Fleet page
// or deliberately hidden. A new variable anywhere in the service's code fails
// this test until it is declared in settings.go.
func TestEverySettingIsDeclaredOrHidden(t *testing.T) {
	declared := map[string]bool{}
	for _, k := range SettingsRegistry(config.Config{}).Keys() {
		declared[k] = true
	}
	for _, k := range hiddenSettings {
		if declared[k] {
			t.Errorf("%s is both declared and hidden", k)
		}
		declared[k] = true
	}
	re := regexp.MustCompile(`(?:getenv|envOr|envFloat|envInt|intEnv|envDuration|durationFromEnvSec|secondsOr|describeTCPListener\(\s*|os\.Getenv|os\.LookupEnv)\(?\s*"([A-Z][A-Z0-9_]+)"`)
	for _, root := range []string{"../../main.go", "../../cmd", "../../internal"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, "/settings.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range re.FindAllSubmatch(src, -1) {
				if !declared[string(m[1])] {
					t.Errorf("%s reads %s, which is neither declared in settings.go nor in hiddenSettings", path, m[1])
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestSettingsReportHidesSecrets(t *testing.T) {
	t.Setenv("SERVICE_CLIENT_SECRET", "very-secret-value-123")
	t.Setenv("FINANCE_BASE_URL", "http://u:p@iag-finance.railway.internal:8080")
	c := config.Config{ServiceClientSecret: "very-secret-value-123", FinanceBaseURL: os.Getenv("FINANCE_BASE_URL"), FuelAuthorizationGateEnabled: true}
	w := httptest.NewRecorder()
	SettingsRegistry(c).Handler()(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/settings", nil))
	var rep settings.Report
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`very-secret|u:p@`).MatchString(w.Body.String()) {
		t.Fatalf("report leaks a secret: %s", w.Body.String())
	}
	for _, v := range rep.Settings {
		if v.Key == "FUEL_AUTHORIZATION_GATE_ENABLED" && (v.Value != true || !v.Critical || len(v.Needs) != 2) {
			t.Fatalf("FUEL_AUTHORIZATION_GATE_ENABLED: %+v", v)
		}
		if v.Key == "FINANCE_BASE_URL" && (v.Value != "http://iag-finance.railway.internal:8080" || v.Source != "deployment") {
			t.Fatalf("FINANCE_BASE_URL: %+v", v)
		}
	}
}
