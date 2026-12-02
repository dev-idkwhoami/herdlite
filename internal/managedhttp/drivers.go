package managedhttp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"herdlite/internal/paths"
	"herdlite/internal/runtimes"
	"herdlite/internal/state"
)

type driver struct {
	detect       func(string) bool
	build        func(context.Context, string, io.Writer, paths.Paths, *paths.Paths) (string, error)
	inputs       func(string, fs.WalkDirFunc) error
	serve        []string
	dbConnection string
	migrate      string
}

var drivers = map[runtimes.ID]driver{
	runtimes.Rust: {Detect, func(ctx context.Context, dir string, log io.Writer, _ paths.Paths, owner *paths.Paths) (string, error) {
		return build(ctx, dir, log, owner)
	}, rustInputs, []string{"serve", "--host", "127.0.0.1", "--port", "0"}, "postgres", "cargo run -- migrate"},
	runtimes.Go: {detectGo, buildGo, goInputs, []string{"serve", "--host", "127.0.0.1", "--port", "0"}, "", "go run . migrate"},
}

func MigrationCommand(id runtimes.ID) string { return drivers[id].migrate }

func DetectRuntime(dir string) (runtimes.ID, error) {
	var detected runtimes.ID
	for id, d := range drivers {
		if !d.detect(dir) {
			continue
		}
		if detected != "" {
			return "", fmt.Errorf("multiple app runtimes detected in %s; use --runtime", dir)
		}
		detected = id
	}
	return detected, nil
}

func detectGo(dir string) bool {
	f, err := os.Open(filepath.Join(dir, "go.mod"))
	if err != nil {
		return false
	}
	defer f.Close()
	block := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line, _, _ := strings.Cut(scanner.Text(), "//")
		parts := strings.Fields(line)
		if len(parts) == 0 {
			continue
		}
		if parts[0] == "require" {
			parts = parts[1:]
			if len(parts) == 1 && parts[0] == "(" {
				block = true
				continue
			}
		} else if parts[0] == ")" {
			block = false
			continue
		} else if !block {
			continue
		}
		if len(parts) >= 2 && strings.Trim(parts[0], `"`) == "go.laravel.com" {
			return true
		}
	}
	return false
}

// BuildProject shares runtime selection with the supervisor, but is a foreground CLI action.
func BuildProject(ctx context.Context, project state.Project, p paths.Paths, log io.Writer) (string, error) {
	return buildProject(ctx, project, p, log, nil)
}

func buildProject(ctx context.Context, project state.Project, p paths.Paths, log io.Writer, owner *paths.Paths) (string, error) {
	d, ok := drivers[project.Runtime]
	if !ok {
		return "", fmt.Errorf("no managed HTTP driver for %q", project.Runtime)
	}
	return d.build(ctx, project.Path, log, p, owner)
}

func buildGo(ctx context.Context, dir string, log io.Writer, p paths.Paths, owner *paths.Paths) (string, error) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("Go is required to build Laravel Go sites: %w", err)
	}
	key := sha256.Sum256([]byte(dir))
	root := filepath.Join(p.CacheDir, "managed-http", fmt.Sprintf("%x", key))
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(root, "build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	dest := filepath.Join(staging, "app")
	cmd := exec.CommandContext(ctx, goTool, "build", "-o", dest, ".")
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	if err := manageBuildCommand(cmd, owner); err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	if owner != nil {
		defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err := cmd.Wait(); err != nil {
		return "", fmt.Errorf("go build: %w", err)
	}
	binary := filepath.Join(root, "app")
	if err := os.Rename(dest, binary); err != nil {
		return "", err
	}
	return binary, nil
}

func goInputs(dir string, visit fs.WalkDirFunc) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != dir {
				switch d.Name() {
				case "node_modules", "vendor", "public", "storage", "target":
					return fs.SkipDir
				}
				if strings.HasPrefix(d.Name(), ".") {
					return fs.SkipDir
				}
			}
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(d.Name(), ".go") || d.Name() == "go.mod" || d.Name() == "go.sum" || d.Name() == "go.work" || d.Name() == "go.work.sum" || strings.HasPrefix(rel, "resources/views/") || strings.HasPrefix(rel, "database/") {
			return visit(path, d, nil)
		}
		return nil
	})
}

func rustInputs(dir string, visit fs.WalkDirFunc) error {
	for _, rel := range []string{"src", "database", "build.rs", "Cargo.toml", "Cargo.lock", ".cargo", "rust-toolchain", "rust-toolchain.toml"} {
		root := filepath.Join(dir, rel)
		if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if os.IsNotExist(err) && path == root {
				return nil
			}
			if err == nil && d.IsDir() {
				return nil
			}
			return visit(path, d, err)
		}); err != nil {
			return err
		}
	}
	return nil
}

func watchStamp(project state.Project) (sourceSnapshot, error) {
	d, ok := drivers[project.Runtime]
	if !ok {
		return sourceSnapshot{}, fmt.Errorf("no managed HTTP driver for %q", project.Runtime)
	}
	h := sha256.New()
	err := d.inputs(project.Path, func(file string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Stat(file)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(project.Path, file)
		fmt.Fprintf(h, "%q:%d:%s\n", rel, info.Size(), strconv.FormatInt(info.ModTime().UnixNano(), 10))
		return nil
	})
	return sourceSnapshot(h.Sum(nil)), err
}
