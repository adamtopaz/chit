package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Pages: an agent keeps content for the human in a .chit folder in its
// working directory, whose files at the top are its pages (Markdown, HTML,
// PDF, images, text), shown in the web app; subfolders hold what they use,
// such as images. The agent writes them with its own tools (chit doesn't
// make the folder, nor remove it); the host lists and reads them for the web
// app, and nothing outside the folder. Agents that share a working directory
// share their pages.

// maxPage is the largest page file the web app may read.
const maxPage = 20 << 20

// pagesFolder is where an agent working in dir keeps its pages.
func pagesFolder(dir string) string { return filepath.Join(dir, ".chit") }

// Page is one of an agent's pages, as the web app lists them.
type Page struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"` // Unix ms
}

// maxPages is how many pages the list has: the hub keeps it, and sends it
// to the web app with the agent's other details.
const maxPages = 200

// listPages lists the pages in a folder (files at its top, not hidden ones),
// by name: with more than maxPages, the newest of them, and how many more
// there are, so a page just written is always among them.
func listPages(dir string) ([]Page, int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []Page{}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	pages := []Page{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, e.Name())) // following a link, as reading does
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		pages = append(pages, Page{Name: e.Name(), Size: info.Size(), Modified: info.ModTime().UnixMilli()})
	}
	more := 0
	if len(pages) > maxPages {
		sort.SliceStable(pages, func(i, j int) bool { return pages[i].Modified > pages[j].Modified })
		more = len(pages) - maxPages
		pages = pages[:maxPages]
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].Name < pages[j].Name })
	return pages, more, nil
}

// pageFile resolves a path within a pages folder (a page, or a file a page
// uses, such as images/chart.png): it must be a file in the folder, links
// included, and not hidden.
func pageFile(dir, name string) (string, error) {
	clean := filepath.Clean("/" + strings.TrimSpace(name))[1:]
	if clean == "" || strings.HasPrefix(filepath.Base(clean), ".") {
		return "", fmt.Errorf("no page %q", name)
	}
	real, err := filepath.EvalSymlinks(filepath.Join(dir, clean))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%s isn't among the agent's pages", name)
		}
		return "", err
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(real, root+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is outside the agent's pages folder", name)
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s isn't a file", name)
	}
	return real, nil
}

// readPage reads a chunk of a page, or of a file a page uses.
func readPage(dir, name string, offset, length int64) (any, error) {
	path, err := pageFile(dir, name)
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
	if info.Size() > maxPage {
		return nil, fmt.Errorf("%s is %s, more than the %s chit shows", name, sizeText(info.Size()), sizeText(maxPage))
	}
	if length <= 0 || length > 1<<20 {
		length = 1 << 20
	}
	b := make([]byte, length)
	n, err := f.ReadAt(b, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return map[string]any{"data": base64.StdEncoding.EncodeToString(b[:n]), "size": info.Size(), "modified": info.ModTime().UnixMilli()}, nil
}

// pagesNote tells an agent about its pages folder, in its instructions.
func pagesNote(dir string) string {
	return "You may keep pages for the human in " + dir + " (make it if it isn't there): the files at its top are your pages, which they see in chit under the Pages icon on your conversation. " +
		"Keep there what's worth showing them as a page (Markdown, HTML, PDF, images or text), written with your usual tools; subfolders can hold what pages use, such as images, by relative path. " +
		"HTML pages may use scripts and outside libraries; they run sandboxed. show_page chooses which page they see first. Agents working in the same folder share it. " +
		"HTML pages can be interactive: in them, chit.send(name, data) records something the human did, which you read with read_page_events, and chit.send(name, data, {wake: true}) also wakes you with it (within a limit the human sets); it returns a promise. " +
		"A page can fetch files in the folder by relative path, such as data you update, to show news without reloading."
}
