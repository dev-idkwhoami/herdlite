package managedhttp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanEnvUsesExampleAndPreservesApplicationSettings(t *testing.T) {
	dir := t.TempDir()
	example := "APP_KEY=\nAPP_NAME='Project'\n# retain me\nDATABASE_URL=postgres://postgres@127.0.0.1/laravel\nCACHE_STORE=database\n"
	writeFixture(t, filepath.Join(dir, ".env.example"), example)
	p, err := PlanEnv(dir, "test-app.test", "test_app", false)
	if err != nil || !p.NeedsKey {
		t.Fatalf("PlanEnv: needs key=%v, err=%v", p.NeedsKey, err)
	}
	if err := p.Apply(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".env")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"APP_URL=https://test-app.test", "APP_NAME='Project'", "CACHE_STORE=database", "# retain me", "DB_CONNECTION=postgres", "DATABASE_URL=postgres://root@127.0.0.1:5432/test_app"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("missing %q", want)
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("new env permissions: %v, %v", info, err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, ".env.example"))
	if string(data) != example {
		t.Fatal("template was changed")
	}
}

func TestPlanEnvRequiresDatabaseConsentAndRetainsKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	before := "export DATABASE_URL = 'postgres://someone:password@example.org/prod' # retain\nAPP_KEY=\"base64:present\"\nCUSTOM=\"first line\nDATABASE_URL=inside-value\nlast line\"\n"
	writeFixture(t, path, before)
	if _, err := PlanEnv(dir, "app.test", "app", false); !errors.Is(err, ErrDatabaseReplacement) {
		t.Fatalf("want database replacement warning, got %v", err)
	}
	p, err := PlanEnv(dir, "app.test", "app", true)
	if err != nil || p.NeedsKey {
		t.Fatalf("PlanEnv: needs key=%v, err=%v", p.NeedsKey, err)
	}
	if err := p.Apply(); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if strings.Contains(string(after), "example.org") || !strings.Contains(string(after), "APP_KEY=\"base64:present\"") || !strings.Contains(string(after), "\nDATABASE_URL=inside-value\n") {
		t.Fatalf("unsafe edit: %q", after)
	}
	if _, err := PlanEnv(dir, "app.test", "app", false); err != nil {
		t.Fatal(err)
	}
}
