package managedhttp

import (
	"path/filepath"
	"strings"
	"testing"

	"herdlite/internal/runtimes"
	"herdlite/internal/state"
)

func TestDetectLaravelGoDependency(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "go.mod")
	for _, value := range []string{"module go.laravel.com", "module app\n// require go.laravel.com v0.1.0", "require example.com/go.laravel.com v0.1.0"} {
		writeFixture(t, manifest, value)
		if got, err := DetectRuntime(dir); err != nil || got != "" {
			t.Fatalf("unrelated module detected: %s (%v)", got, err)
		}
	}
	for _, value := range []string{"require go.laravel.com v0.1.0", "require (\n\tgo.laravel.com v0.1.0 // direct\n)"} {
		writeFixture(t, manifest, "module app\n"+value)
		if got, err := DetectRuntime(dir); err != nil || got != runtimes.Go {
			t.Fatalf("Go detection: %s (%v)", got, err)
		}
	}
	writeFixture(t, filepath.Join(dir, "Cargo.toml"), "[dependencies]\nlaravel-rust = '0.1'\n")
	if _, err := DetectRuntime(dir); err == nil {
		t.Fatal("mixed project did not require explicit runtime")
	}
}

func TestLaravelGoEnvironmentUsesUnnamedDatabase(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, ".env.example"), "DATABASE_URL=postgres://postgres@127.0.0.1/starter\nAPP_KEY=\n")
	plan, err := PlanProjectEnv(state.Project{Path: dir, Domain: "app.test", Runtime: runtimes.Go}, "app", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plan.after), "DATABASE_URL=postgres://root@127.0.0.1:5432/app\n") || strings.Contains(string(plan.after), "DB_CONNECTION=postgres") {
		t.Fatalf("Go must use the URL-based default connection: %s", plan.after)
	}
}
