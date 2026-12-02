package main

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Attachments are files the human attaches to messages for an agent. The hub
// passes them to the agent's host in chunks, and the host keeps them in a
// private folder for each agent, which the agent may read: images go to the
// model as images, and other files are named by their path.

// attachRoot is the folder that holds every agent's attachments.
func attachRoot() string {
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "chit", "attachments")
}

var (
	attachIDRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// attachDir is the folder of one agent's attachments.
func attachDir(agentID string) (string, error) {
	if !attachIDRE.MatchString(agentID) {
		return "", errors.New("bad agent ID")
	}
	return filepath.Join(attachRoot(), agentID), nil
}

// safeName makes a file name safe to keep: letters, digits, dots, dashes and
// underscores, not starting with a dot.
func safeName(name string) string {
	name = unsafeName.ReplaceAllString(filepath.Base(name), "_")
	name = strings.TrimLeft(name, ".")
	if len(name) > 100 {
		name = name[len(name)-100:]
	}
	if name == "" || name == "_" {
		name = "file"
	}
	return name
}

// putFile writes a chunk of an attachment: the first chunk starts the file,
// and the last finishes it, returning where it is.
func putFile(agentID, id, name, data string, first, last bool) (any, error) {
	dir, err := attachDir(agentID)
	if err != nil || !attachIDRE.MatchString(id) {
		return nil, errors.New("bad attachment ID")
	}
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, errors.New("bad data")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, id+"-"+safeName(name))
	part := path + ".part"
	flags := os.O_WRONLY | os.O_CREATE | os.O_APPEND
	if first {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flags, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(part)
		return nil, err
	}
	if !last {
		return map[string]any{}, nil
	}
	if err := os.Rename(part, path); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return map[string]any{"path": path, "size": info.Size()}, nil
}

// findFile is the path of an agent's attachment, by its ID.
func findFile(agentID, id string) (string, error) {
	dir, err := attachDir(agentID)
	if err != nil || !attachIDRE.MatchString(id) {
		return "", errors.New("bad attachment ID")
	}
	matches, _ := filepath.Glob(filepath.Join(dir, id+"-*"))
	for _, m := range matches {
		if !strings.HasSuffix(m, ".part") {
			return m, nil
		}
	}
	return "", errors.New("the file isn't on this machine any more")
}

// getFile reads a chunk of an attachment, for the human to see it.
func getFile(agentID, id string, offset, length int64) (any, error) {
	path, err := findFile(agentID, id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if length <= 0 || length > 1<<20 {
		length = 1 << 20
	}
	b := make([]byte, length)
	n, err := f.ReadAt(b, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return map[string]any{"data": base64.StdEncoding.EncodeToString(b[:n]), "size": info.Size()}, nil
}

// deleteFile removes an attachment the human took back before sending it.
func deleteFile(agentID, id string) (any, error) {
	path, err := findFile(agentID, id)
	if err != nil {
		return map[string]any{}, nil
	}
	return map[string]any{}, os.Remove(path)
}

// inAttachDir reports whether path is one of the agent's attachments, so a
// path the hub names can't point elsewhere.
func inAttachDir(agentID, path string) bool {
	dir, err := attachDir(agentID)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(dir, filepath.Clean(path))
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !strings.Contains(rel, string(filepath.Separator))
}

// cleanAttachments removes attachments older than 30 days.
func cleanAttachments() {
	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	filepath.Walk(attachRoot(), func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && info.ModTime().Before(cutoff) {
			os.Remove(path)
		}
		return nil
	})
}

// modelImage is an image a model may be shown: a format it reads, small
// enough to send inline. It returns the image's type, or "".
func modelImage(path string) (string, []byte) {
	info, err := os.Stat(path)
	if err != nil || info.Size() > 5<<20 {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	switch t := http.DetectContentType(b); t {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return t, b
	}
	return "", nil
}
