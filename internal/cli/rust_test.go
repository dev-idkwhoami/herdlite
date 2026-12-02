package cli

import (
	"bytes"
	"path/filepath"
	"testing"

	"herdlite/internal/app"
	"herdlite/internal/state"
)

func TestRustViteRunnerPersistsAndRejectsUnsupportedRunners(t *testing.T) {
	var out, stderr bytes.Buffer
	a := &app.App{
		Out: &out, Err: &stderr, Store: state.NewStore(filepath.Join(t.TempDir(), "state.db")),
	}
	check := func(want string) {
		t.Helper()
		out.Reset()
		if code := runRust(a, []string{"vite-runner"}); code != 0 || out.String() != want+"\n" {
			t.Fatalf("vite-runner: exit %d, output %q, want %s", code, out.String(), want)
		}
	}
	check("bun")
	if code := runRust(a, []string{"vite-runner", "npm"}); code != 0 {
		t.Fatalf("setting npm failed: %s", &stderr)
	}
	if code := runRust(a, []string{"vite-runner", "pnpm"}); code == 0 {
		t.Fatal("accepted an unsupported runner")
	}
	check("npm")
}
