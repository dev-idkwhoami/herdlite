package managedhttp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"herdlite/internal/paths"
	"herdlite/internal/state"
)

type viteServer struct {
	process  *managedProcess
	log      *os.File
	hotFile  string
	port     string
	external *url.URL
}

const viteRunnerKey = "rust_vite_runner"

// ViteRunner is an installation-wide choice for managed application sites.
func ViteRunner(store *state.Store) (string, error) {
	runner, found, err := store.MetaValue(viteRunnerKey)
	if err != nil {
		return "", err
	}
	if !found {
		return "bun", nil
	}
	return runner, validateViteRunner(runner)
}

func SetViteRunner(store *state.Store, runner string) error {
	if err := validateViteRunner(runner); err != nil {
		return err
	}
	return store.SetMetaValue(viteRunnerKey, runner)
}

func validateViteRunner(runner string) error {
	if runner != "bun" && runner != "npm" {
		return fmt.Errorf("unknown Vite runner %q; choose bun or npm", runner)
	}
	return nil
}

func viteArgs(runner, port string) []string {
	args := []string{"run", "--bun", "dev:vite"}
	if runner == "npm" {
		args = []string{"run", "dev:vite", "--"}
	}
	return append(args, "--host", "127.0.0.1", "--port", port, "--strictPort")
}

func (s *Supervisor) viteLogPath(project state.Project) string {
	return ViteLogPath(s.paths, project)
}

func ViteLogPath(p paths.Paths, project state.Project) string {
	return filepath.Join(p.LogDir, "vite-"+project.Name+".log")
}

// Sites with no dedicated Vite script can still serve built assets or use a
// frontend they manage themselves. Never start the compound npm dev script.
func (s *Supervisor) startVite(ctx context.Context, project state.Project) (*viteServer, error) {
	data, err := os.ReadFile(filepath.Join(project.Path, "package.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var manifest struct{ Scripts map[string]string }
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("read frontend scripts: %w", err)
	}
	if strings.TrimSpace(manifest.Scripts["dev:vite"]) == "" {
		return nil, nil
	}
	hot := filepath.Join(project.Path, "public", "hot")
	if existing, _ := hotURL(hot); viteResponds(ctx, existing) {
		// A manually started Vite owns this marker and its process. Leave both alone.
		return &viteServer{external: existing}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(s.viteLogPath(project), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*viteServer, error) {
		fmt.Fprintln(log, err)
		log.Close()
		return nil, err
	}
	runner, err := ViteRunner(s.store)
	if err != nil {
		return fail(err)
	}
	executable, err := exec.LookPath(runner)
	if err != nil {
		return fail(fmt.Errorf("Vite runner %q is not available on the HerdLite daemon's PATH; install it or switch runners with herdlite runtime vite-runner: %w", runner, err))
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fail(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	// strictPort makes a bind race fail visibly rather than accepting a stale
	// marker or a different site's server. Laravel writes the marker itself.
	cmd := exec.Command(executable, viteArgs(runner, port)...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = project.Path, log, log
	fmt.Fprintf(log, "\n[%s] Starting Vite for %s with %s on port %s\n", time.Now().Format(time.RFC3339), project.Domain, runner, port)
	process, err := startManaged(cmd, s.paths)
	if err != nil {
		return fail(err)
	}
	return &viteServer{process: process, log: log, hotFile: hot, port: port}, nil
}

func (v *viteServer) waitReady(ctx context.Context) error {
	tick := time.NewTicker(35 * time.Millisecond)
	defer tick.Stop()
	for {
		if target, _ := hotURL(v.hotFile); target != nil && target.Port() == v.port && viteResponds(ctx, target) {
			return nil
		}
		select {
		case <-v.process.done:
			return fmt.Errorf("Vite exited before it was ready")
		case <-ctx.Done():
			return fmt.Errorf("wait for Vite: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func (v *viteServer) stop() {
	if v == nil || v.process == nil {
		return
	}
	v.process.stop()
	// The plugin normally removes this on exit. Only remove the marker if it
	// still advertises this launch's port, so a manually restarted Vite survives.
	if target, info := hotURL(v.hotFile); target != nil && target.Port() == v.port {
		if current, err := os.Lstat(v.hotFile); err == nil && os.SameFile(info, current) {
			_ = os.Remove(v.hotFile)
		}
	}
	v.log.Close()
}

func (v *viteServer) waitForExternalExit(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !viteResponds(ctx, v.external) {
				return
			}
		}
	}
}

func hotURL(path string) (*url.URL, os.FileInfo) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	u, err := url.Parse(strings.TrimSpace(string(data)))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, nil
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, nil
	}
	return u, info
}

var viteProbe = &http.Client{
	Timeout:       250 * time.Millisecond,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func viteResponds(ctx context.Context, target *url.URL) bool {
	if target == nil {
		return false
	}
	u := *target
	u.Path = strings.TrimSuffix(target.Path, "/") + "/@vite/client"
	u.RawPath = ""
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	res, err := viteProbe.Do(r)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	return err == nil && res.StatusCode == http.StatusOK && strings.Contains(res.Header.Get("Content-Type"), "javascript")
}
