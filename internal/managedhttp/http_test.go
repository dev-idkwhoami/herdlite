package managedhttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"herdlite/internal/paths"
	"herdlite/internal/runtimes"
	"herdlite/internal/state"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		os.Exit(testServer())
	}
	if len(os.Args) > 2 && os.Args[1] == "run" && (os.Args[2] == "dev:vite" || os.Args[2] == "--bun") {
		os.Exit(testViteServer())
	}
	os.Exit(m.Run())
}

func testServer() int {
	if strings.Join(os.Args[1:], " ") != "serve --host 127.0.0.1 --port 0" {
		return 2
	}
	f, err := os.OpenFile("starts", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 3
	}
	fmt.Fprintln(f, os.Getpid())
	f.Close()
	if filepath.Base(os.Args[0]) == "bad-server" {
		fmt.Fprintln(os.Stderr, "replacement failed to boot")
		return 4
	}
	if _, err := os.Stat("fail"); err == nil {
		fmt.Fprintln(os.Stderr, "intentional boot error")
		return 4
	}
	if data, err := os.ReadFile("delay"); err == nil {
		ms, _ := strconv.Atoi(string(data))
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
	server, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 5
	}
	fmt.Fprintf(os.Stderr, "Server running at `http://%s`. Press Ctrl+C to stop.\n", server.Addr())
	err = http.Serve(server, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pid" {
			fmt.Fprint(w, os.Getpid())
			return
		}
		if r.URL.Path == "/stream" {
			fmt.Fprintln(w, "connected")
			w.(http.Flusher).Flush()
			for i := 0; i < 200; i++ {
				if _, err := os.Stat("release-stream"); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		fmt.Fprintf(w, "%s %s %s %s", r.Method, r.URL.RequestURI(), r.Host, r.Header.Get("X-Forwarded-Proto"))
	}))
	fmt.Fprintln(os.Stderr, err)
	return 6
}

func supervisorFixture(t *testing.T) (*Supervisor, state.Project) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("sandbox does not permit loopback sockets: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "Cargo.toml"), "[package]\nname='fixture'")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	store := state.NewStore(filepath.Join(dir, "state.db"))
	project, err := store.AddProjectWithOptions(dir, state.ProjectOptions{Name: "rust-fixture", Runtime: runtimes.Rust, HTTPBinary: exe})
	if err != nil {
		t.Fatal(err)
	}
	s := NewSupervisor(context.Background(), store, paths.Paths{LogDir: dir})
	s.build = func(_ context.Context, project state.Project, _ io.Writer) (string, error) {
		return project.HTTPBinary, nil
	}
	s.startup = 4 * time.Second
	t.Cleanup(s.Close)
	return s, project
}

func request(s *Supervisor, project state.Project, method, path string, navigation bool) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, "https://"+project.Domain+path, nil)
	if navigation {
		r.Header.Set("Accept", "text/html")
		r.Header.Set("Sec-Fetch-Mode", "navigate")
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	s.ServeHTTP(w, r)
	return w
}

func startCount(t *testing.T, project state.Project) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(project.Path, "starts"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return len(strings.Fields(string(data)))
}

func TestConcurrentColdRequestsReuseOneServer(t *testing.T) {
	s, project := supervisorFixture(t)
	s.splash = 2 * time.Second
	if w := request(s, project, http.MethodGet, StatusPath, false); w.Code != 503 || startCount(t, project) != 0 {
		t.Fatalf("readiness polling must not start a site: %d", w.Code)
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := request(s, project, http.MethodGet, "/deep/a%2Fb?a=1&a=2", true)
			want := "GET /deep/a%2Fb?a=1&a=2 rust-fixture.test https"
			if w.Code != 200 || w.Body.String() != want {
				t.Errorf("response = %d %q, want %q", w.Code, w.Body.String(), want)
			}
		}()
	}
	wg.Wait()
	if n := startCount(t, project); n != 1 {
		t.Fatalf("started %d processes", n)
	}
}

func TestSlowStartSplashButNoSplashForPostOrAPI(t *testing.T) {
	s, project := supervisorFixture(t)
	s.splash = 10 * time.Millisecond
	writeFixture(t, filepath.Join(project.Path, "delay"), "350")
	w := request(s, project, http.MethodGet, "/deep?back=1", true)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "Starting rust-fixture.test") || w.Header().Get("Location") != "" {
		t.Fatalf("not an in-place splash: %d %s", w.Code, w.Body)
	}
	if script := strings.SplitN(strings.SplitN(w.Body.String(), "<script>", 2)[1], "</script>", 2)[0]; script != splashScript {
		t.Fatal("rendered JavaScript does not match the CSP-hashed script")
	}
	if w := request(s, project, http.MethodGet, StatusPath, false); w.Code != 202 {
		t.Fatalf("status during startup = %d", w.Code)
	}
	var wg sync.WaitGroup
	for _, r := range [][2]string{{"POST", "/form"}, {"GET", "/api/data"}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := request(s, project, r[0], r[1], true)
			if w.Code != 200 || !strings.HasPrefix(w.Body.String(), r[0]+" "+r[1]) {
				t.Errorf("%s %s: %d %s", r[0], r[1], w.Code, w.Body)
			}
		}()
	}
	wg.Wait()
	if w := request(s, project, http.MethodGet, StatusPath, false); w.Code != 204 {
		t.Fatalf("ready = %d", w.Code)
	}
	w = request(s, project, http.MethodGet, "/deep?back=1", true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "/deep?back=1") || startCount(t, project) != 1 {
		t.Fatalf("splash reload did not reuse the app: %d %s", w.Code, w.Body)
	}
}

func TestFailedStartupShowsLogAndLeavesAPINonHTML(t *testing.T) {
	s, project := supervisorFixture(t)
	s.splash = time.Second
	writeFixture(t, filepath.Join(project.Path, "fail"), "")
	w := request(s, project, http.MethodGet, "/", true)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "Site did not start") || !strings.Contains(w.Body.String(), "rust-rust-fixture.log") {
		t.Fatalf("failure page = %d %s", w.Code, w.Body)
	}
	w = request(s, project, http.MethodPost, "/", true)
	if w.Code != 503 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("POST failure = %d %s", w.Code, w.Body)
	}
	log, err := os.ReadFile(s.logPath(project))
	if err != nil || !strings.Contains(string(log), "intentional boot error") {
		t.Fatalf("missing application error: %v, %q", err, log)
	}
}

func TestIdleShutdownKeepsInFlightResponseAndUnlinkStopsProcess(t *testing.T) {
	s, project := supervisorFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = project.Domain
		s.ServeHTTP(w, r)
	}))
	defer server.Close()
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(server.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	s.mu.Lock()
	p := s.sites[project.Domain]
	s.mu.Unlock()
	s.reap(time.Now().Add(2 * s.idle))
	if err := p.ctx.Err(); err != nil {
		t.Fatalf("stopped with an active stream: %v", err)
	}
	writeFixture(t, filepath.Join(project.Path, "release-stream"), "")
	if n, err := resp.Body.Read(make([]byte, 4096)); n == 0 || err != nil {
		t.Fatalf("stream did not produce output: %d %v", n, err)
	}
	resp.Body.Close()
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		active := p.active
		s.mu.Unlock()
		if active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.reap(time.Now().Add(2 * s.idle))
	waitStopped(t, p)
	if w := request(s, project, http.MethodGet, "/", false); w.Code != 200 || startCount(t, project) != 2 {
		t.Fatalf("idle site did not restart: %d %s", w.Code, w.Body)
	}
	s.mu.Lock()
	p = s.sites[project.Domain]
	s.mu.Unlock()
	if _, err := s.store.RemoveProject(project.Name); err != nil {
		t.Fatal(err)
	}
	s.reap(time.Now())
	waitStopped(t, p)
	if w := request(s, project, http.MethodGet, "/", false); w.Code != 404 {
		t.Fatalf("unlinked site returned %d", w.Code)
	}
}

func waitStopped(t *testing.T, p *instance) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(4 * time.Second):
		t.Fatal("process did not stop")
	}
}

func TestRebuildAndEnvEditsRetireOldServer(t *testing.T) {
	s, project := supervisorFixture(t)
	start := func() *instance {
		t.Helper()
		w := request(s, project, http.MethodGet, "/", false)
		if w.Code != 200 {
			t.Fatalf("app response = %d %s", w.Code, w.Body)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.sites[project.Domain]
	}
	old := start()
	binary := filepath.Join(project.Path, "updated-server")
	if err := os.Symlink(project.HTTPBinary, binary); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetHTTPBinary(project, binary); err != nil {
		t.Fatal(err)
	}
	if updated := start(); old == updated || startCount(t, project) != 2 {
		t.Fatal("request did not pick up the rebuilt app")
	}
	waitStopped(t, old)
	old = start()
	writeFixture(t, filepath.Join(project.Path, ".env"), "APP_DEBUG=true\n")
	s.reap(time.Now())
	waitStopped(t, old)
	if got := request(s, project, http.MethodGet, StatusPath, false); got.Code != 503 || startCount(t, project) != 2 {
		t.Fatal("env change should retire the process without waking it")
	}
	if updated := start(); old == updated || startCount(t, project) != 3 {
		t.Fatal("request did not restart app after editing .env")
	}
}
