package managedhttp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/BurntSushi/toml"
	"herdlite/internal/paths"
)

const crate = "laravel-rust"

type manifest struct {
	Package      struct{ Workspace string }
	Dependencies map[string]any
	Target       map[string]struct{ Dependencies map[string]any }
	Workspace    struct{ Dependencies map[string]any }
}

// Detect recognizes the Laravel dependency, not the package name or a generic Rust crate.
func Detect(dir string) bool {
	var m manifest
	if _, err := toml.DecodeFile(filepath.Join(dir, "Cargo.toml"), &m); err != nil {
		return false
	}
	maps := []map[string]any{m.Dependencies}
	for _, target := range m.Target {
		maps = append(maps, target.Dependencies)
	}
	for _, deps := range maps {
		for name, dep := range deps {
			if dependencyName(name, dep) == crate {
				return true
			}
			if spec, ok := dep.(map[string]any); ok && spec["workspace"] == true {
				workspace := m.Workspace.Dependencies
				if workspace == nil {
					parent := m.Package.Workspace
					if parent != "" {
						workspace = workspaceDeps(filepath.Join(dir, parent))
					} else {
						for cursor := filepath.Dir(dir); cursor != dir; cursor = filepath.Dir(cursor) {
							if workspace = workspaceDeps(cursor); workspace != nil || filepath.Dir(cursor) == cursor {
								break
							}
						}
					}
				}
				if shared, found := workspace[name]; found && dependencyName(name, shared) == crate {
					return true
				}
			}
		}
	}
	return false
}

func dependencyName(name string, dep any) string {
	if spec, ok := dep.(map[string]any); ok {
		if name, ok := spec["package"].(string); ok {
			return name
		}
	}
	return name
}

func workspaceDeps(dir string) map[string]any {
	var m manifest
	if _, err := toml.DecodeFile(filepath.Join(dir, "Cargo.toml"), &m); err != nil {
		return nil
	}
	return m.Workspace.Dependencies
}

type cargoTarget struct {
	Name string
	Kind []string
}

type cargoPackage struct {
	ID           string
	Name         string
	ManifestPath string `json:"manifest_path"`
	DefaultRun   string `json:"default_run"`
	Targets      []cargoTarget
}

func (p cargoPackage) binary() (string, error) {
	var bins []string
	for _, t := range p.Targets {
		if len(t.Kind) == 1 && t.Kind[0] == "bin" {
			bins = append(bins, t.Name)
		}
	}
	for _, bin := range bins {
		if bin == p.DefaultRun || (p.DefaultRun == "" && bin == p.Name) {
			return bin, nil
		}
	}
	if len(bins) == 1 {
		return bins[0], nil
	}
	return "", fmt.Errorf("set package.default-run in Cargo.toml to select the Laravel Rust server binary")
}

// Build lets Cargo select the output path (custom target directories and workspace layouts included).
func Build(ctx context.Context, dir string, out io.Writer) (string, error) {
	return build(ctx, dir, out, nil)
}

func build(ctx context.Context, dir string, out io.Writer, owner *paths.Paths) (string, error) {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		return "", fmt.Errorf("Cargo is required to build Laravel Rust sites: %w", err)
	}
	metadata := exec.CommandContext(ctx, cargo, "metadata", "--no-deps", "--format-version", "1")
	metadata.Dir, metadata.Stderr = dir, out
	if err := manageBuildCommand(metadata, owner); err != nil {
		return "", err
	}
	data, err := metadata.Output()
	if err != nil {
		return "", fmt.Errorf("cargo metadata: %w", err)
	}
	var info struct{ Packages []cargoPackage }
	if err := json.Unmarshal(data, &info); err != nil {
		return "", fmt.Errorf("decode cargo metadata: %w", err)
	}
	local, err := filepath.EvalSymlinks(filepath.Join(dir, "Cargo.toml"))
	if err != nil {
		return "", err
	}
	for _, pkg := range info.Packages {
		remote, err := filepath.EvalSymlinks(pkg.ManifestPath)
		if err != nil || remote != local {
			continue
		}
		bin, err := pkg.binary()
		if err != nil {
			return "", err
		}
		// The Laravel starter can share its name with the framework dependency.
		cmd := exec.CommandContext(ctx, cargo, "build", "--package", pkg.ID, "--bin", bin, "--message-format=json-render-diagnostics")
		cmd.Dir, cmd.Stderr = dir, out
		if err := manageBuildCommand(cmd, owner); err != nil {
			return "", err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return "", err
		}
		if err := cmd.Start(); err != nil {
			return "", err
		}
		if owner != nil {
			defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		binary, parseErr := buildArtifact(stdout, pkg.ID, bin)
		if parseErr != nil {
			_, _ = io.Copy(io.Discard, stdout)
		}
		if err := cmd.Wait(); err != nil {
			return "", fmt.Errorf("cargo build: %w", err)
		}
		if parseErr != nil {
			return "", parseErr
		}
		if !filepath.IsAbs(binary) {
			return "", fmt.Errorf("Cargo did not report an absolute path for the %s executable", bin)
		}
		return binary, nil
	}
	return "", fmt.Errorf("link the Laravel Rust package directory containing its own Cargo.toml")
}

func manageBuildCommand(cmd *exec.Cmd, owner *paths.Paths) error {
	if owner == nil {
		return nil
	}
	if err := configureManaged(cmd, *owner); err != nil {
		return err
	}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return nil
}

func buildArtifact(stdout io.Reader, packageID, target string) (string, error) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	binary := ""
	for scanner.Scan() {
		var message struct {
			Reason     string
			PackageID  string `json:"package_id"`
			Target     cargoTarget
			Executable string
		}
		if json.Unmarshal(scanner.Bytes(), &message) == nil &&
			message.Reason == "compiler-artifact" && message.PackageID == packageID &&
			message.Target.Name == target && message.Executable != "" {
			binary = message.Executable
		}
	}
	return binary, scanner.Err()
}

func GenerateKey(ctx context.Context, projectDir, binary string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, binary, "key:generate")
	cmd.Dir, cmd.Stdout, cmd.Stderr = projectDir, out, out
	return cmd.Run()
}
