package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Files that agents name in their messages, for the human to read in the
// web app: a path, absolute or relative to the agent's folder, inside the
// folders this machine allows, and never one that holds credentials.

// maxReadFile is the largest file the web app may read.
const maxReadFile = 20 << 20

// secretPaths are paths under home whose files hold credentials: chit's own,
// SSH and GPG keys, and other tools' logins.
var secretPaths = []string{
	".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker", ".netrc", ".git-credentials", ".pgpass",
	".config/chit", ".local/share/chit", ".local/state/chit", ".config/gh", ".config/gcloud", ".config/sops",
	".claude/.credentials.json", ".claude.json", ".codex/auth.json", ".password-store",
}

// isSecret says whether a file (a real, absolute path) may hold credentials.
func isSecret(path string) bool {
	if home, err := os.UserHomeDir(); err == nil {
		if h, err := filepath.EvalSymlinks(home); err == nil {
			home = h
		}
		for _, s := range secretPaths {
			p := filepath.Join(home, s)
			if path == p || strings.HasPrefix(path, p+string(filepath.Separator)) {
				return true
			}
		}
	}
	base := strings.ToLower(filepath.Base(path))
	switch {
	case base == ".env" || strings.HasPrefix(base, ".env."),
		strings.HasSuffix(base, ".pem"), strings.HasSuffix(base, ".key"), strings.HasSuffix(base, ".p12"), strings.HasSuffix(base, ".pfx"),
		strings.HasPrefix(base, "id_rsa"), strings.HasPrefix(base, "id_ed25519"), strings.HasPrefix(base, "id_ecdsa"):
		return true
	}
	return false
}

// agentFile resolves a path an agent's message names: ~, file:// and paths
// relative to the agent's folder; it must be a file inside the roots that
// isn't secret.
func (h *host) agentFile(agentID, path string) (string, error) {
	a := h.agent(agentID)
	if a == nil {
		return "", errors.New("no such agent on this machine")
	}
	a.mu.Lock()
	dir := a.cfg.Dir
	a.mu.Unlock()
	home, _ := os.UserHomeDir()
	expand := func(p string) string {
		if rest, ok := strings.CutPrefix(p, "~"); ok && home != "" && (rest == "" || rest[0] == '/') {
			return home + rest
		}
		return p
	}
	path = strings.TrimPrefix(strings.TrimSpace(path), "file://")
	path = expand(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(expand(dir), path)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%s doesn't exist", path)
		}
		return "", err
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s isn't a file", path)
	}
	if _, err := h.checkDir(filepath.Dir(real)); err != nil {
		return "", fmt.Errorf("%s is outside the folders this machine allows", path)
	}
	if isSecret(real) {
		return "", fmt.Errorf("%s may hold credentials, so chit doesn't show it", path)
	}
	return real, nil
}

// readFile reads a chunk of a file an agent's message names.
func (h *host) readFile(agentID, path string, offset, length int64) (any, error) {
	real, err := h.agentFile(agentID, path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(real)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() > maxReadFile {
		return nil, fmt.Errorf("%s is %s, more than the %s chit shows", path, sizeText(fi.Size()), sizeText(maxReadFile))
	}
	if length <= 0 || length > 1<<20 {
		length = 1 << 20
	}
	b := make([]byte, length)
	n, err := f.ReadAt(b, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return map[string]any{"data": base64.StdEncoding.EncodeToString(b[:n]), "size": fi.Size(), "path": real,
		"modified": fi.ModTime().UnixMilli()}, nil
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
