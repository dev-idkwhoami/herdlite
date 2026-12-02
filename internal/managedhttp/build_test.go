package managedhttp

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"herdlite/internal/paths"
)

func writeFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDetectRequiresFrameworkDependency(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Cargo.toml")
	for _, tc := range []struct {
		name, manifest string
		want           bool
	}{
		{"ordinary Rust", "[package]\nname = 'laravel-rust'\n[dependencies]\nserde = '1'", false},
		{"direct", "[dependencies]\nlaravel-rust = { version = '0.1' }", true},
		{"renamed", "[dependencies]\nframework = { package = 'laravel-rust', version = '0.1' }", true},
		{"different crate with same alias", "[dependencies]\nlaravel-rust = { package = 'other-crate' }", false},
		{"dev dependency", "[dev-dependencies]\nlaravel-rust = '0.1'", false},
		{"target dependency", "[target.'cfg(unix)'.dependencies]\nlaravel-rust = '0.1'", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFixture(t, path, tc.manifest)
			if got := Detect(root); got != tc.want {
				t.Fatalf("Detect = %v, want %v", got, tc.want)
			}
		})
	}
	writeFixture(t, path, "[workspace.dependencies]\nframework = { package = 'laravel-rust', version = '0.1' }")
	member := filepath.Join(root, "app")
	writeFixture(t, filepath.Join(member, "Cargo.toml"), "[dependencies]\nframework.workspace = true")
	if !Detect(member) || Detect(root) {
		t.Fatal("only the workspace member actually using Laravel should be detected")
	}
}

func TestCargoSelectsActualExecutable(t *testing.T) {
	pkg := cargoPackage{Name: "other", DefaultRun: "server", Targets: []cargoTarget{{"other", []string{"bin"}}, {"server", []string{"bin"}}}}
	name, err := pkg.binary()
	if err != nil || name != "server" {
		t.Fatalf("binary = %q, %v", name, err)
	}
	stream := strings.NewReader(`nondiagnostic output
{"reason":"compiler-artifact","package_id":"other","target":{"name":"server"},"executable":"/not/ours"}
{"reason":"compiler-artifact","package_id":"ours","target":{"name":"server"},"executable":"/custom/target/server"}`)
	binary, err := buildArtifact(stream, "ours", name)
	if err != nil || binary != "/custom/target/server" {
		t.Fatalf("artifact = %q, %v", binary, err)
	}
}

func TestBuildWithSameNamedDependency(t *testing.T) {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("Cargo is not installed")
	}
	root := t.TempDir()
	app := filepath.Join(root, "starter")
	target := filepath.Join(root, "output")
	t.Setenv("CARGO_HOME", filepath.Join(root, "cargo-home"))
	t.Setenv("CARGO_TARGET_DIR", target)
	t.Setenv("CARGO_NET_OFFLINE", "true")
	writeFixture(t, filepath.Join(app, "Cargo.toml"), `[package]
name = "laravel-rust"
version = "0.1.0"
edition = "2021"

[dependencies]
framework = { package = "laravel-rust", path = "../framework" }
`)
	writeFixture(t, filepath.Join(app, "src", "main.rs"), "fn main() { framework::run(); }")
	writeFixture(t, filepath.Join(root, "framework", "Cargo.toml"), `[package]
name = "laravel-rust"
version = "0.1.4"
edition = "2021"
`)
	writeFixture(t, filepath.Join(root, "framework", "src", "lib.rs"), "pub fn run() {}")

	ambiguous := exec.Command(cargo, "build", "--package", "laravel-rust", "--bin", "laravel-rust")
	ambiguous.Dir = app
	if output, err := ambiguous.CombinedOutput(); err == nil || !strings.Contains(string(output), "is ambiguous") {
		t.Fatalf("expected ambiguous package name, got %v: %s", err, output)
	}
	binary, err := build(context.Background(), app, io.Discard, &paths.Paths{RuntimeDir: root})
	if err != nil || binary != filepath.Join(target, "debug", "laravel-rust") {
		t.Fatalf("build = %q, %v", binary, err)
	}
}
