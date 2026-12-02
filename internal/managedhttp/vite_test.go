package managedhttp

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"herdlite/internal/paths"
)

func testViteServer() int {
	runner := filepath.Base(os.Args[0])
	if len(os.Args) != 9 || strings.Join(os.Args[1:], " ") != strings.Join(viteArgs(runner, os.Args[7]), " ") {
		return 2
	}
	if err := os.WriteFile("vite-runner", []byte(runner), 0o600); err != nil {
		return 3
	}
	if err := os.WriteFile("vite-pid", []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return 3
	}
	if data, err := os.ReadFile("vite-delay"); err == nil {
		ms, _ := strconv.Atoi(string(data))
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
	if _, err := os.Stat("vite-fail"); err == nil {
		fmt.Fprintln(os.Stderr, "fixture Vite failure")
		return 4
	}
	l, err := net.Listen("tcp4", "127.0.0.1:"+os.Args[7])
	if err != nil {
		return 5
	}
	defer l.Close()
	if err := os.WriteFile("public/hot", []byte("http://"+l.Addr().String()), 0o600); err != nil {
		return 6
	}
	_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		fmt.Fprintln(w, "export {}")
	}))
	return 7
}

func viteFixture(t *testing.T, dir string) {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, runner := range []string{"bun", "npm"} {
		if err := os.Symlink(exe, filepath.Join(bin, runner)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFixture(t, filepath.Join(dir, "package.json"), `{"scripts":{"dev:vite":"fixture"}}`)
	if err := os.MkdirAll(filepath.Join(dir, "public"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestViteUsesConfiguredRunnerOnNextStart(t *testing.T) {
	s, project := supervisorFixture(t)
	viteFixture(t, project.Path)
	assertRunner := func(want string) {
		t.Helper()
		if response := request(s, project, http.MethodGet, "/", false); response.Code != 200 {
			t.Fatalf("%s startup returned %d: %s", want, response.Code, response.Body)
		}
		used, err := os.ReadFile(filepath.Join(project.Path, "vite-runner"))
		if err != nil || string(used) != want {
			t.Fatalf("launched runner %q, want %q (%v)", used, want, err)
		}
	}
	assertRunner("bun")
	if err := SetViteRunner(s.store, "npm"); err != nil {
		t.Fatal(err)
	}
	assertRunner("bun") // An already running server is not interrupted.
	s.mu.Lock()
	p := s.sites[project.Domain]
	s.mu.Unlock()
	s.reap(time.Now().Add(2 * s.idle))
	waitStopped(t, p)
	assertRunner("npm")
}

func TestViteJoinsReadinessAndStopsWithSite(t *testing.T) {
	s, project := supervisorFixture(t)
	viteFixture(t, project.Path)
	s.splash = 20 * time.Millisecond
	writeFixture(t, filepath.Join(project.Path, "vite-delay"), "300")
	if got := request(s, project, http.MethodGet, "/", true); got.Code != 503 || !strings.Contains(got.Body.String(), "Starting") {
		t.Fatalf("expected frontend startup splash, got %d %s", got.Code, got.Body)
	}
	if got := request(s, project, http.MethodGet, "/", false); got.Code != 200 {
		t.Fatalf("request did not wait for both processes: %d %s", got.Code, got.Body)
	}
	hot := filepath.Join(project.Path, "public", "hot")
	if target, _ := hotURL(hot); target == nil {
		t.Fatal("Vite did not publish its URL")
	}
	s.mu.Lock()
	p := s.sites[project.Domain]
	s.mu.Unlock()
	s.reap(time.Now().Add(2 * s.idle))
	waitStopped(t, p)
	if _, err := os.Stat(hot); !os.IsNotExist(err) {
		t.Fatalf("left a stale hot file: %v", err)
	}
	for _, file := range []string{"starts", "vite-pid"} {
		data, err := os.ReadFile(filepath.Join(project.Path, file))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		if p, err := readProc(pid); err == nil && p.state != "Z" {
			t.Errorf("%s process %d still alive", file, pid)
		}
	}
}

func TestViteFailureStopsReadyRustPeer(t *testing.T) {
	s, project := supervisorFixture(t)
	viteFixture(t, project.Path)
	s.splash = time.Second
	writeFixture(t, filepath.Join(project.Path, "vite-delay"), "150")
	writeFixture(t, filepath.Join(project.Path, "vite-fail"), "")
	if got := request(s, project, http.MethodGet, "/", true); got.Code != 503 || !strings.Contains(got.Body.String(), "vite-rust-fixture.log") {
		t.Fatalf("expected a Vite failure with log path, got %d %s", got.Code, got.Body)
	}
	s.mu.Lock()
	p := s.sites[project.Domain]
	s.mu.Unlock()
	waitStopped(t, p)
	if n := startCount(t, project); n != 1 {
		t.Fatalf("expected a paired Rust process, got %d", n)
	}
	groups, err := ownedGroups(s.paths, true)
	if err != nil || len(groups) != 0 {
		t.Fatalf("left managed groups after startup failure: %v %v", groups, err)
	}
}

func TestPurgePreservesManuallyStartedAndLiveManagedProcessesByDefault(t *testing.T) {
	config := paths.Paths{RuntimeDir: t.TempDir()}
	pid := os.Getpid()
	start := func(marker string) *exec.Cmd {
		t.Helper()
		cmd := exec.Command("sleep", "60")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if marker != "" {
			cmd.Env = append(os.Environ(), marker)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	manual := start("")
	orphan := start(ownerPrefix(config) + fmt.Sprintf("%d:0", pid))
	owner, err := readProc(pid)
	if err != nil {
		t.Fatal(err)
	}
	live := start(ownerPrefix(config) + fmt.Sprintf("%d:%s", pid, owner.started))
	for deadline := time.Now().Add(time.Second); ; {
		groups, err := ownedGroups(config, true)
		if err != nil {
			t.Fatal(err)
		}
		if groups[orphan.Process.Pid] && groups[live.Process.Pid] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("could not find both fixture groups: %v", groups)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if count, err := Purge(config, false); count != 1 || err != nil {
		t.Fatalf("orphan purge = %d, %v", count, err)
	}
	if p, _ := readProc(live.Process.Pid); p.state == "Z" || p.state == "" {
		t.Fatal("orphan purge terminated live managed process")
	}
	if count, err := Purge(config, true); count != 1 || err != nil {
		t.Fatalf("purge all = %d, %v", count, err)
	}
	if p, _ := readProc(manual.Process.Pid); p.state == "Z" || p.state == "" {
		t.Fatal("purge terminated manual process")
	}
}
