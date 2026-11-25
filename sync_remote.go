package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Remote is the dumb storage on the server: one encrypted file, read and written whole.
type Remote interface {
	Fetch(ctx context.Context) (data []byte, exists bool, err error)
	Put(ctx context.Context, data []byte) error
}

// scpRemote uses the system's ssh/scp, so ~/.ssh/config, keys and the agent all apply.
// Nothing runs on the server except the file transfer and one `mv` that swaps the
// uploaded file into place (so a broken upload never leaves a half-written file).
type scpRemote struct{ host, path string }

var (
	validHost = regexp.MustCompile(`^[A-Za-z0-9._@-]+$`)
	validPath = regexp.MustCompile(`^[A-Za-z0-9._/~-]+$`)
)

func checkRemoteTarget(host, path string) error {
	if !validHost.MatchString(host) || strings.HasPrefix(host, "-") {
		return errors.New("host can only contain letters, digits and . _ @ - (for ports, jump hosts etc. use an entry from ~/.ssh/config)")
	}
	if !validPath.MatchString(path) || strings.HasPrefix(path, "-") || strings.HasSuffix(path, "/") {
		return errors.New("file path can only contain letters, digits and . _ / ~ - (e.g. startpage.sync or sync/startpage.sync)")
	}
	return nil
}

func newSCPRemote(host, path string) Remote { return &scpRemote{host, path} }

var sshOpts = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=15"}

func run(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return &sshError{msg}
	}
	return nil
}

type sshError struct{ msg string }

func (e *sshError) Error() string {
	hint := ""
	switch {
	case strings.Contains(e.msg, "Permission denied"):
		hint = " (is your SSH key loaded? The app can't ask for a key password, so the key must be in your SSH agent.)"
	case strings.Contains(e.msg, "Could not resolve"), strings.Contains(e.msg, "timed out"):
		hint = " (check the host name and your connection)"
	case strings.Contains(e.msg, "Host key verification failed"):
		hint = " (connect once with `ssh` in a terminal to accept the server's key)"
	}
	return "ssh: " + e.msg + hint
}

func (r *scpRemote) Fetch(ctx context.Context) ([]byte, bool, error) {
	dir, err := os.MkdirTemp("", "startpage-sync-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	local := filepath.Join(dir, "remote")
	args := append(append([]string{"-q"}, sshOpts...), "--", r.host+":"+r.path, local)
	if err := run(ctx, "scp", args...); err != nil {
		if strings.Contains(err.Error(), "No such file") {
			return nil, false, nil
		}
		return nil, false, err
	}
	data, err := os.ReadFile(local)
	return data, err == nil, err
}

func (r *scpRemote) Put(ctx context.Context, data []byte) error {
	dir, err := os.MkdirTemp("", "startpage-sync-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	local := filepath.Join(dir, "upload")
	if err := os.WriteFile(local, data, 0o600); err != nil {
		return err
	}
	tmp := r.path + ".uploading"
	args := append(append([]string{"-q"}, sshOpts...), "--", local, r.host+":"+tmp)
	if err := run(ctx, "scp", args...); err != nil {
		return err
	}
	// Paths are validated to plain characters, so this is safe for the remote shell.
	return run(ctx, "ssh", append(append([]string{}, sshOpts...), "--", r.host, fmt.Sprintf("mv -f -- %s %s", tmp, r.path))...)
}
