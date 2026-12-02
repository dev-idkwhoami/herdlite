package rustsite

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"herdlite/internal/state"
)

const (
	buildReady int32 = iota
	buildQueued
	buildFailed
)

const buildTimeout = 5 * time.Minute

type backendServer struct {
	process *managedProcess
	address string
	binary  string
	// The instance's backendMu protects leases and retirement.
	uses     int
	retiring bool
	drained  chan struct{}
}

func (p *instance) useBackend() (*backendServer, func()) {
	p.backendMu.Lock()
	defer p.backendMu.Unlock()
	b := p.backend
	if b == nil {
		return nil, nil
	}
	b.uses++
	return b, func() {
		p.backendMu.Lock()
		defer p.backendMu.Unlock()
		b.uses--
		if b.retiring && b.uses == 0 {
			close(b.drained)
		}
	}
}

func (p *instance) swapBackend(next *backendServer) *backendServer {
	p.backendMu.Lock()
	defer p.backendMu.Unlock()
	old := p.backend
	p.backend = next
	if old != nil {
		old.retiring = true
		if old.uses == 0 {
			close(old.drained)
		}
	}
	return old
}

type sourceSnapshot [sha256.Size]byte

// Vite owns frontend changes. Skip generated paths, and include Rust inputs
// beyond src, particularly embedded migrations and build scripts.
func sourceStamp(dir string) (sourceSnapshot, error) {
	h := sha256.New()
	for _, path := range []string{"src", "database", "build.rs", "Cargo.toml", "Cargo.lock", ".cargo", "rust-toolchain", "rust-toolchain.toml"} {
		root := filepath.Join(dir, path)
		if err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
			if os.IsNotExist(err) && file == root {
				return nil
			}
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := os.Stat(file)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dir, file)
			fmt.Fprintf(h, "%q:%d:%d\n", rel, info.Size(), info.ModTime().UnixNano())
			return nil
		}); err != nil {
			return sourceSnapshot{}, err
		}
	}
	return sourceSnapshot(h.Sum(nil)), nil
}

func (s *Supervisor) buildCurrent(ctx context.Context, project state.Project, log io.Writer) (string, sourceSnapshot, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", sourceSnapshot{}, err
		}
		before, err := sourceStamp(project.Path)
		if err != nil {
			return "", before, err
		}
		binary, err := s.build(ctx, project, log)
		if err != nil {
			return "", before, err
		}
		after, err := sourceStamp(project.Path)
		if err != nil || before == after {
			return binary, after, err
		}
		fmt.Fprintln(log, "Rust inputs changed during the build; checking the newer version.")
	}
}

type buildResult struct {
	backend *backendServer
	stamp   sourceSnapshot
	err     error
}

func (s *Supervisor) rebuildBackend(ctx context.Context, project state.Project, log *os.File) buildResult {
	buildCtx, cancel := context.WithTimeout(ctx, buildTimeout)
	binary, stamp, err := s.buildCurrent(buildCtx, project, log)
	cancel()
	if err != nil {
		return buildResult{stamp: stamp, err: err}
	}
	if err := ctx.Err(); err != nil {
		return buildResult{stamp: stamp, err: err}
	}
	b, ready, err := s.spawnBackend(project, binary, log)
	if err != nil {
		return buildResult{stamp: stamp, err: err}
	}
	startup, stopStartup := context.WithTimeout(ctx, s.startup)
	defer stopStartup()
	select {
	case b.address = <-ready:
		select {
		case <-b.process.done:
			err = fmt.Errorf("replacement Rust server exited: %v", b.process.err)
		default:
			return buildResult{backend: b, stamp: stamp}
		}
	case <-b.process.done:
		err = fmt.Errorf("replacement Rust server did not start: %v", b.process.err)
	case <-startup.Done():
		err = fmt.Errorf("wait for replacement Rust server: %w", startup.Err())
	}
	b.process.stop()
	return buildResult{stamp: stamp, err: err}
}

func (s *Supervisor) watchBackend(p *instance, current *backendServer, baseline sourceSnapshot, log *os.File, viteDone <-chan struct{}, viteExit func() error) {
	ctx, cancel := context.WithCancel(p.ctx)
	var retired sync.WaitGroup
	var pending <-chan buildResult
	defer func() {
		close(p.offline)
		cancel()
		p.swapBackend(nil)
		current.process.stop()
		if pending != nil {
			if result := <-pending; result.backend != nil {
				result.backend.process.stop()
			}
		}
		retired.Wait()
	}()
	ticker := time.NewTicker(s.watchInterval)
	defer ticker.Stop()
	observed, attempted := baseline, baseline
	artifact, _ := os.Stat(current.binary)
	force := false
	var changedAt time.Time
	failure := false
	observe := func(now time.Time) {
		stamp, err := sourceStamp(p.project.Path)
		if err != nil {
			if !failure {
				fmt.Fprintf(log, "Rust source check failed: %v\n", err)
			}
			failure = true
			p.buildState.Store(buildFailed)
			return
		}
		if stamp != observed {
			observed, changedAt = stamp, now
		}
		// Also notice an external cargo build or a manual HerdLite rebuild
		// without tearing down the current process as soon as the file changes.
		if pending == nil {
			info, _ := os.Stat(current.binary)
			if !sameFileInfo(info, artifact) {
				artifact, force, changedAt = info, true, now
			}
		}
		if stamp != attempted || force {
			p.buildState.Store(buildQueued)
			if pending == nil && now.Sub(changedAt) >= 300*time.Millisecond {
				attempted = stamp
				force = false
				result := make(chan buildResult, 1)
				pending = result
				fmt.Fprintln(log, "Rebuilding Rust after a source change …")
				go func() { result <- s.rebuildBackend(ctx, p.project, log) }()
			}
		} else if pending == nil {
			if failure {
				p.buildState.Store(buildFailed)
			} else {
				p.buildState.Store(buildReady)
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(log, "HerdLite stopped the site.")
			return
		case <-current.process.done:
			fmt.Fprintf(log, "Rust server exited: %v\n", current.process.err)
			return
		case <-viteDone:
			fmt.Fprintln(log, viteExit())
			return
		case ack := <-p.checkSource:
			observe(time.Now())
			close(ack)
		case now := <-ticker.C:
			observe(now)
		case result := <-pending:
			pending = nil
			if result.stamp != (sourceSnapshot{}) {
				attempted = result.stamp
			}
			artifact, _ = os.Stat(current.binary)
			failure = result.err != nil
			if failure {
				fmt.Fprintf(log, "Rust rebuild failed; still serving the last working build: %v\n", result.err)
				p.buildState.Store(buildFailed)
				continue
			}
			newest, err := sourceStamp(p.project.Path)
			if err != nil || newest != result.stamp {
				result.backend.process.stop()
				observe(time.Now())
				continue
			}
			old := p.swapBackend(result.backend)
			current = result.backend
			artifact, _ = os.Stat(current.binary)
			retired.Add(1)
			go func() {
				defer retired.Done()
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				select {
				case <-old.drained:
				case <-timer.C:
				case <-ctx.Done():
				}
				old.process.stop()
			}()
			fmt.Fprintln(log, "New Rust build is ready.")
			observe(time.Now())
		}
	}
}
