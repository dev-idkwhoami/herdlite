package managedhttp

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"herdlite/internal/paths"
)

// Keep the marker from older releases so remake can also find their orphans.
const ownerEnv = "HERDLITE_RUST_PROCESS_OWNER"

type managedProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error // read only after done closes
}

func startManaged(cmd *exec.Cmd, config paths.Paths) (*managedProcess, error) {
	if err := configureManaged(cmd, config); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &managedProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func configureManaged(cmd *exec.Cmd, config paths.Paths) error {
	pid := os.Getpid()
	owner, err := readProc(pid)
	if err != nil {
		return fmt.Errorf("identify HerdLite process: %w", err)
	}
	cmd.Env = append(cmd.Environ(), ownerPrefix(config)+fmt.Sprintf("%d:%s", pid, owner.started))
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Setpgid: true}
	cmd.WaitDelay = 500 * time.Millisecond
	return nil
}

func (p *managedProcess) stop() {
	if p == nil {
		return
	}
	group := -p.cmd.Process.Pid
	_ = syscall.Kill(group, syscall.SIGTERM)
	timer := time.NewTimer(1200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
	}
	// The leader (especially npm) can exit before the subprocesses it spawned.
	_ = syscall.Kill(group, syscall.SIGKILL)
	<-p.done
}

func ownerPrefix(config paths.Paths) string {
	key := sha256.Sum256([]byte(filepath.Clean(config.RuntimeDir)))
	return fmt.Sprintf("%s=%x:", ownerEnv, key)
}

type procIdentity struct {
	group   int
	state   string
	started string
}

func readProc(pid int) (procIdentity, error) {
	path := filepath.Join("/proc", strconv.Itoa(pid), "stat")
	data, err := os.ReadFile(path)
	if err != nil {
		return procIdentity{}, err
	}
	// The command name in parentheses can contain spaces and parentheses.
	end := bytes.LastIndexByte(data, ')')
	fields := strings.Fields(string(data[end+1:]))
	if end < 0 || len(fields) <= 19 {
		return procIdentity{}, fmt.Errorf("invalid Linux process identity for PID %d", pid)
	}
	group, err := strconv.Atoi(fields[2])
	return procIdentity{group: group, state: fields[0], started: fields[19]}, err
}

// ownedGroups only selects same-user tagged process groups within this HerdLite
// installation. A PID and its kernel start time distinguish a live daemon from
// a PID reused after a crash. Never fall back to matching executable names.
func ownedGroups(config paths.Paths, all bool) (map[int]bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	prefix := []byte(ownerPrefix(config))
	groups := map[int]bool{}
	selfGroup := syscall.Getpgrp()
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		path := filepath.Join("/proc", entry.Name(), "environ")
		info, err := os.Stat(path)
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			continue
		}
		original, err := readProc(pid)
		if err != nil || original.group <= 1 || original.group == selfGroup || original.state == "Z" || original.state == "X" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, value := range bytes.Split(data, []byte{0}) {
			if !bytes.HasPrefix(value, prefix) {
				continue
			}
			owner, started, ok := strings.Cut(string(value[len(prefix):]), ":")
			ownerPID, err := strconv.Atoi(owner)
			if !ok || err != nil || ownerPID <= 1 || started == "" {
				break
			}
			if !all {
				if daemon, err := readProc(ownerPID); err == nil && daemon.started == started && daemon.state != "Z" && daemon.state != "X" {
					break
				}
			}
			if proc, err := readProc(pid); err == nil && proc.started == original.started && proc.group == original.group && proc.state != "Z" && proc.state != "X" {
				groups[proc.group] = true
			}
			break
		}
	}
	return groups, nil
}

// Purge stops orphaned process groups by default. With all, it also stops
// currently supervised sites without unlinking or stopping shared services.
func Purge(config paths.Paths, all bool) (int, error) {
	groups, err := ownedGroups(config, all)
	if err != nil || len(groups) == 0 {
		return 0, err
	}
	var result error
	signal := func(ids map[int]bool, sig syscall.Signal) {
		for id := range ids {
			if groups[id] {
				if err := syscall.Kill(-id, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
					result = errors.Join(result, fmt.Errorf("signal process group %d: %w", id, err))
				}
			}
		}
	}
	signal(groups, syscall.SIGTERM)
	deadline := time.Now().Add(1500 * time.Millisecond)
	forced := false
	for {
		remaining, err := ownedGroups(config, all)
		if err != nil {
			return len(groups), errors.Join(err, result)
		}
		found := false
		for id := range remaining {
			found = found || groups[id]
		}
		if !found {
			return len(groups), result
		}
		if time.Now().After(deadline) {
			if forced {
				return len(groups), errors.Join(result, fmt.Errorf("some managed process groups are still present after SIGKILL"))
			}
			signal(remaining, syscall.SIGKILL)
			forced = true
			deadline = time.Now().Add(500 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
