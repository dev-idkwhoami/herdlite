package managedhttp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"herdlite/internal/paths"
	"herdlite/internal/runtimes"
	"herdlite/internal/state"
)

func SocketPath(p paths.Paths) string {
	return filepath.Join(p.RuntimeDir, "site-proxy", "http.sock")
}

type Supervisor struct {
	store                 *state.Store
	paths                 paths.Paths
	ctx                   context.Context
	cancel                context.CancelFunc
	mu                    sync.Mutex
	sites                 map[string]*instance
	idle, splash, startup time.Duration
	build                 func(context.Context, state.Project, io.Writer) (string, error)
	watchInterval         time.Duration
}

type instance struct {
	project              state.Project
	envFile              os.FileInfo
	ctx                  context.Context
	cancel               context.CancelFunc
	ready, done, offline chan struct{}
	result               startupResult // read only after ready closes
	active               int
	lastUsed             time.Time
	finished             time.Time // guarded by supervisor mutex
	buildState           atomic.Int32
	backendMu            sync.Mutex
	backend              *backendServer
	checkSource          chan chan struct{}
}

type startupResult struct {
	err error
}

func NewSupervisor(ctx context.Context, store *state.Store, paths paths.Paths) *Supervisor {
	ctx, cancel := context.WithCancel(ctx)
	return &Supervisor{
		store: store, paths: paths, ctx: ctx, cancel: cancel, sites: make(map[string]*instance),
		idle: 5 * time.Minute, splash: 500 * time.Millisecond, startup: 15 * time.Second,
		watchInterval: 500 * time.Millisecond,
		build: func(ctx context.Context, project state.Project, out io.Writer) (string, error) {
			return buildProject(ctx, project, paths, out, &paths)
		},
	}
}

func (s *Supervisor) Close() {
	s.cancel()
	s.mu.Lock()
	var pending []<-chan struct{}
	for _, p := range s.sites {
		pending = append(pending, p.done)
	}
	s.mu.Unlock()
	for _, done := range pending {
		<-done
	}
}

func (s *Supervisor) Watch() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-tick.C:
			s.reap(now)
		}
	}
}

func (s *Supervisor) reap(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for domain, p := range s.sites {
		if p.ctx.Err() == nil {
			project, linked, err := s.store.ManagedProjectByDomain(domain)
			stale := err == nil && (!linked || !p.matches(project))
			if stale || (p.active == 0 && now.Sub(p.lastUsed) >= s.idle) {
				p.cancel()
			}
		}
		if !p.finished.IsZero() && (p.ctx.Err() != nil || now.Sub(p.lastUsed) >= s.idle) {
			delete(s.sites, domain)
		}
	}
}

func (p *instance) matches(project state.Project) bool {
	if project.Runtime != p.project.Runtime || project.HTTPBinary != p.project.HTTPBinary || project.Path != p.project.Path || project.Name != p.project.Name {
		return false
	}
	return sameFile(filepath.Join(project.Path, ".env"), p.envFile)
}

func sameFile(path string, previous os.FileInfo) bool {
	info, _ := os.Stat(path)
	return sameFileInfo(info, previous)
}

func sameFileInfo(info, previous os.FileInfo) bool {
	if info == nil || previous == nil {
		return info == nil && previous == nil
	}
	return os.SameFile(info, previous) && info.ModTime().Equal(previous.ModTime()) && info.Size() == previous.Size()
}

func (s *Supervisor) acquire(ctx context.Context, project state.Project) (*instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		p := s.sites[project.Domain]
		if p != nil {
			if !p.matches(project) {
				p.cancel()
			}
			if p.ctx.Err() != nil && p.finished.IsZero() {
				// Wait for the old binary during an explicit rebuild; never keep
				// duplicate servers for the same project.
				s.mu.Unlock()
				select {
				case <-p.done:
				case <-ctx.Done():
				}
				s.mu.Lock()
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				var linked bool
				var err error
				project, linked, err = s.store.ManagedProjectByDomain(project.Domain)
				if err != nil || !linked {
					return nil, fmt.Errorf("Rust site is no longer available")
				}
				continue
			}
			// A small retry window deduplicates bursts of requests after a failure.
			if p.ctx.Err() != nil || (!p.finished.IsZero() && time.Since(p.finished) >= time.Second) {
				p = nil
			}
		}
		if p == nil {
			envFile, _ := os.Stat(filepath.Join(project.Path, ".env"))
			runCtx, cancel := context.WithCancel(s.ctx)
			p = &instance{project: project, envFile: envFile, ctx: runCtx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{}), offline: make(chan struct{}), checkSource: make(chan chan struct{}), lastUsed: time.Now()}
			s.sites[project.Domain] = p
			go s.run(p)
		}
		p.active++
		return p, nil
	}
}

func (s *Supervisor) release(p *instance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.active--
	p.lastUsed = time.Now()
}

func (s *Supervisor) run(p *instance) {
	defer func() {
		s.mu.Lock()
		p.finished = time.Now()
		close(p.done)
		s.mu.Unlock()
	}()
	setResult := func(result startupResult) {
		p.result = result
		close(p.ready)
	}
	logPath := s.logPath(p.project)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		setResult(startupResult{err: fmt.Errorf("open Rust log: %w", err)})
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "\n[%s] Starting %s\n", time.Now().Format(time.RFC3339), p.project.Domain)
	failed := func(err error) {
		fmt.Fprintln(f, err)
		setResult(startupResult{err: err})
	}
	// Let Cargo check freshness on a cold visit. It also checks inputs outside
	// the app, such as workspace dependencies, without work on warm requests.
	buildCtx, cancelBuild := context.WithTimeout(p.ctx, buildTimeout)
	binary, stamp, err := s.buildCurrent(buildCtx, p.project, f)
	cancelBuild()
	if err != nil {
		failed(fmt.Errorf("Rust build: %w", err))
		return
	}
	startup, cancelStartup := context.WithTimeout(p.ctx, s.startup)
	defer cancelStartup()
	vite, err := s.startVite(startup, p.project)
	if err != nil {
		failed(fmt.Errorf("start Vite: %w", err))
		return
	}
	defer vite.stop()
	var viteReady <-chan error
	var viteDone <-chan struct{}
	viteExit := func() error {
		if vite != nil && vite.process != nil {
			return fmt.Errorf("Vite exited: %v", vite.process.err)
		}
		return fmt.Errorf("the existing Vite server is no longer reachable")
	}
	if vite != nil && vite.process != nil {
		ready := make(chan error, 1)
		viteReady, viteDone = ready, vite.process.done
		go func() { ready <- vite.waitReady(startup) }()
	} else if vite != nil {
		ctx, cancel := context.WithCancel(p.ctx)
		defer cancel()
		done := make(chan struct{})
		viteDone = done
		go func() { defer close(done); vite.waitForExternalExit(ctx) }()
	}

	if err := startup.Err(); err != nil {
		failed(err)
		return
	}
	backend, ready, err := s.spawnBackend(p.project, binary, f)
	if err != nil {
		failed(err)
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			close(p.offline)
			backend.process.stop()
		}
	}()

	for ready != nil || viteReady != nil {
		select {
		case backend.address = <-ready:
			ready = nil
		case err := <-viteReady:
			if err != nil {
				failed(err)
				return
			}
			viteReady = nil
		case <-backend.process.done:
			failed(fmt.Errorf("Rust server exited before the site was ready: %v", backend.process.err))
			return
		case <-viteDone:
			failed(viteExit())
			return
		case <-startup.Done():
			failed(fmt.Errorf("wait for Rust and Vite readiness: %w", startup.Err()))
			return
		}
	}
	cancelStartup()
	p.swapBackend(backend)
	setResult(startupResult{})
	handedOff = true
	s.watchBackend(p, backend, stamp, f, viteDone, viteExit)
}

func (s *Supervisor) spawnBackend(project state.Project, binary string, out *os.File) (*backendServer, <-chan string, error) {
	// Laravel binds its own ephemeral port and announces it after boot.
	d, ok := drivers[project.Runtime]
	if !ok {
		return nil, nil, fmt.Errorf("no managed HTTP driver for %q", project.Runtime)
	}
	address := make(chan string, 1)
	cmd := exec.Command(binary, d.serve...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = project.Path, &startupOutput{log: out, address: address}, &startupOutput{log: out, address: address}
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "CLICOLOR_FORCE=0")
	process, err := startManaged(cmd, s.paths)
	if err != nil {
		return nil, nil, err
	}
	return &backendServer{process: process, binary: binary, drained: make(chan struct{})}, address, nil
}

func (s *Supervisor) logPath(project state.Project) string {
	return BackendLogPath(s.paths, project)
}

func BackendLogPath(p paths.Paths, project state.Project) string {
	d, _ := runtimes.Lookup(project.Runtime)
	return filepath.Join(p.LogDir, strings.ToLower(d.Label)+"-"+project.Name+".log")
}

var startupBanner = regexp.MustCompile("^Server running at `http://(127\\.0\\.0\\.1:[0-9]{1,5})`\\. Press Ctrl\\+C to stop\\.$")

type startupOutput struct {
	log            io.Writer
	address        chan string
	line           []byte
	discard, found bool
}

func (w *startupOutput) Write(p []byte) (int, error) {
	n, err := w.log.Write(p)
	for len(p) > 0 && !w.found {
		i := bytes.IndexByte(p, '\n')
		end := len(p)
		if i >= 0 {
			end = i
		}
		if !w.discard && len(w.line)+end <= 4096 {
			w.line = append(w.line, p[:end]...)
		} else {
			w.discard = true
		}
		if i < 0 {
			break
		}
		if !w.discard {
			match := startupBanner.FindSubmatch(bytes.TrimSpace(w.line))
			if len(match) == 2 {
				address := string(match[1])
				_, rawPort, _ := net.SplitHostPort(address)
				port, _ := strconv.Atoi(rawPort)
				if port > 0 && port <= 65535 {
					select {
					case w.address <- address:
					default:
					}
					w.found = true
				}
			}
		}
		w.line = w.line[:0]
		w.discard = false
		p = p[i+1:]
	}
	return n, err
}
