package managedhttp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"herdlite/internal/state"
)

func until(t *testing.T, description string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if check() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func TestRustSaveRebuildsWhileOldServerKeepsServing(t *testing.T) {
	s, project := supervisorFixture(t)
	s.watchInterval = 30 * time.Millisecond
	viteFixture(t, project.Path)
	src := filepath.Join(project.Path, "src", "main.rs")
	writeFixture(t, src, "old source")
	var builds atomic.Int32
	buildStarted, finishBuild := make(chan struct{}), make(chan struct{})
	s.build = func(ctx context.Context, p state.Project, _ io.Writer) (string, error) {
		if builds.Add(1) == 2 {
			close(buildStarted)
			select {
			case <-finishBuild:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return p.HTTPBinary, nil
	}
	initial := request(s, project, http.MethodGet, "/pid", false)
	if initial.Code != 200 {
		t.Fatalf("cold request: %d %s", initial.Code, initial.Body)
	}
	viteBefore, err := os.ReadFile(filepath.Join(project.Path, "vite-pid"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		writeFixture(t, src, fmt.Sprintf("edited source %d", i))
		time.Sleep(30 * time.Millisecond)
	}
	select {
	case <-buildStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("save did not schedule an automatic rebuild")
	}
	if got := request(s, project, http.MethodGet, "/pid", false); got.Code != 200 || got.Body.String() != initial.Body.String() || got.Header().Get("X-HerdLite-Rust-Build") != "rebuilding" {
		t.Fatalf("working version unavailable during build: %d %s", got.Code, got.Body)
	}
	if got := request(s, project, http.MethodGet, "/", true); got.Code != 503 || !strings.Contains(got.Body.String(), "Rebuilding rust-fixture.test") {
		t.Fatalf("browser refresh didn't show the rebuild: %d %s", got.Code, got.Body)
	}
	close(finishBuild)
	until(t, "replacement Rust process", func() bool {
		got := request(s, project, http.MethodGet, "/pid", false)
		return got.Code == 200 && got.Body.String() != initial.Body.String() && got.Header().Get("X-HerdLite-Rust-Build") == ""
	})
	viteAfter, err := os.ReadFile(filepath.Join(project.Path, "vite-pid"))
	if err != nil || string(viteBefore) != string(viteAfter) || builds.Load() != 2 {
		t.Fatalf("builds = %d, Vite PID changed from %s to %s (%v)", builds.Load(), viteBefore, viteAfter, err)
	}
}

func TestRustFailedCompileAndFailedBootPreserveLastGood(t *testing.T) {
	s, project := supervisorFixture(t)
	s.watchInterval = 25 * time.Millisecond
	src := filepath.Join(project.Path, "src", "main.rs")
	writeFixture(t, src, "working")
	bad := filepath.Join(project.Path, "bad-server")
	if err := os.Symlink(project.HTTPBinary, bad); err != nil {
		t.Fatal(err)
	}
	var builds atomic.Int32
	s.build = func(_ context.Context, p state.Project, _ io.Writer) (string, error) {
		builds.Add(1)
		contents, _ := os.ReadFile(src)
		switch string(contents) {
		case "compile error":
			return "", fmt.Errorf("fixture compilation error")
		case "boot error":
			return bad, nil
		default:
			return p.HTTPBinary, nil
		}
	}
	old := request(s, project, http.MethodGet, "/pid", false)
	if old.Code != 200 {
		t.Fatalf("cold request: %d %s", old.Code, old.Body)
	}
	for i, edit := range []string{"compile error", "boot error"} {
		writeFixture(t, src, edit)
		until(t, edit, func() bool {
			got := request(s, project, http.MethodGet, "/pid", true)
			return builds.Load() == int32(i+2) && got.Code == 503 && got.Header().Get("X-HerdLite-Rust-Build") == "last-working-build" && strings.Contains(got.Body.String(), ">Rust rebuild failed</h1>") && strings.Contains(got.Body.String(), "Open the last working build")
		})
		if got := request(s, project, http.MethodGet, "/pid?"+lastGoodParam+"=1", true); got.Code != 200 || got.Body.String() != old.Body.String() || got.Header().Get("X-HerdLite-Rust-Build") != "last-working-build" {
			t.Fatalf("lost last working server: %d %s", got.Code, got.Body)
		}
	}
	writeFixture(t, src, "fixed")
	until(t, "successful recovery", func() bool {
		got := request(s, project, http.MethodGet, "/pid", true)
		return got.Code == 200 && got.Body.String() != old.Body.String()
	})
	if builds.Load() != 4 {
		t.Fatalf("failed builds retried without an edit: %d", builds.Load())
	}
}

func TestColdWakeChecksRustChangesMadeWhileIdle(t *testing.T) {
	s, project := supervisorFixture(t)
	src := filepath.Join(project.Path, "src", "main.rs")
	writeFixture(t, src, "initial")
	builds := make(chan string, 5)
	s.build = func(_ context.Context, p state.Project, _ io.Writer) (string, error) {
		data, err := os.ReadFile(src)
		builds <- string(data)
		return p.HTTPBinary, err
	}
	if got := request(s, project, http.MethodGet, "/pid", true); got.Code != 200 || <-builds != "initial" {
		t.Fatalf("initial request did not check the build: %d %s", got.Code, got.Body)
	}
	s.mu.Lock()
	p := s.sites[project.Domain]
	s.mu.Unlock()
	s.reap(time.Now().Add(2 * s.idle))
	waitStopped(t, p)
	writeFixture(t, src, "edited while idle")
	if got := request(s, project, http.MethodGet, "/pid", true); got.Code != 200 || <-builds != "edited while idle" {
		t.Fatalf("wake did not check the new version: %d %s", got.Code, got.Body)
	}
}

func TestCargoRebuildSwapsExecutableAfterSave(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("Cargo is not installed")
	}
	s, project := supervisorFixture(t)
	s.watchInterval = 30 * time.Millisecond
	t.Setenv("CARGO_HOME", filepath.Join(project.Path, "cargo-home"))
	t.Setenv("CARGO_TARGET_DIR", filepath.Join(project.Path, "target"))
	t.Setenv("CARGO_NET_OFFLINE", "true")
	s.build = func(ctx context.Context, p state.Project, log io.Writer) (string, error) {
		return build(ctx, p.Path, log, &s.paths)
	}
	writeFixture(t, filepath.Join(project.Path, "Cargo.toml"), "[package]\nname='fixture'\nversion='0.1.0'\nedition='2021'\n")
	src := filepath.Join(project.Path, "src", "main.rs")
	const program = `use std::{io::{Read, Write}, net::TcpListener};
fn main() -> std::io::Result<()> {
    let server = TcpListener::bind("127.0.0.1:0")?;
    eprintln!("Server running at \x60http://{}\x60. Press Ctrl+C to stop.", server.local_addr()?);
    for mut conn in server.incoming().flatten() {
        let _ = conn.read(&mut [0u8; 8192]);
        let body = "__VERSION__";
        let _ = write!(conn, "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", body.len(), body);
    }
    Ok(())
}`
	writeFixture(t, src, strings.Replace(program, "__VERSION__", "before edit", 1))
	if got := request(s, project, http.MethodGet, "/", false); got.Code != 200 || got.Body.String() != "before edit" {
		log, _ := os.ReadFile(s.logPath(project))
		t.Fatalf("initial Cargo startup: %d %s\n%s", got.Code, got.Body, log)
	}
	writeFixture(t, src, strings.Replace(program, "__VERSION__", "after edit", 1))
	until(t, "HTTP response from recompiled Rust source", func() bool {
		got := request(s, project, http.MethodGet, "/", false)
		return got.Code == 200 && got.Body.String() == "after edit"
	})
}
