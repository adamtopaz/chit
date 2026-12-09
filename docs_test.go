package main

import (
	"os"
	"strings"
	"testing"
)

func TestDocs(t *testing.T) {
	contents := readDocs("", "")
	for _, want := range []string{"How it works", "Wake rules", "Interactive pages", "Logging in", "Introduction"} {
		if !strings.Contains(contents, want) {
			t.Errorf("the contents lack %q:\n%s", want, contents)
		}
	}
	// Headings in code blocks aren't sections.
	if strings.Contains(contents, "flake inputs") {
		t.Errorf("a comment in a code block became a section:\n%s", contents)
	}
	if len(contents) > 4000 {
		t.Errorf("the contents are %d bytes long", len(contents))
	}

	pages := readDocs("pages", "")
	if !strings.HasPrefix(pages, "(How it works › Pages)\n\n- **Pages.**") || strings.Contains(pages, "**Interactive pages.**") {
		t.Errorf("topic pages:\n%s", pages)
	}
	if w := readDocs("WAKE", ""); !strings.Contains(w, "**Wake rules.**") {
		t.Errorf("topic WAKE, by the start of its name:\n%s", w)
	}
	// A long section comes as its topics.
	if h := readDocs("how it works", ""); !strings.HasPrefix(h, "This section is long") || !strings.Contains(h, "Webhooks") || len(h) > maxDocSection {
		t.Errorf("topic how it works:\n%s", h)
	}
	if d := readDocs("deploying the hub", ""); !strings.HasPrefix(d, "## Deploying the hub") || !strings.Contains(d, "### Logging in") {
		t.Errorf("a section reads with its subsections:\n%s", d)
	}
	if all := readDocs("all", ""); all != readme {
		t.Error("topic all isn't the whole README")
	}

	s := readDocs("", "webhook URL")
	if !strings.HasPrefix(s, "## How it works › Webhooks") || strings.Contains(s, "base64url") || len(s) > maxDocSearch+1000 {
		t.Errorf("search webhook URL:\n%s", s)
	}
	if s := readDocs("", "xyzzy plugh"); !strings.HasPrefix(s, "Nothing in chit's documentation") {
		t.Errorf("a search that finds nothing:\n%s", s)
	}
	// Words in no one passage still find the topics with the most of them.
	if s := readDocs("", "pages wakes limit"); !strings.Contains(s, "these match best") || !strings.Contains(s, "## How it works › Interactive pages") {
		t.Errorf("search pages wakes limit:\n%s", s)
	}
	// An unknown topic searches instead.
	if s := readDocs("cron", ""); !strings.Contains(s, "Searching for it instead") || !strings.Contains(s, "Schedules") {
		t.Errorf("topic cron:\n%s", s)
	}
	if os.Getenv("CHIT_SHOW_DOCS") != "" {
		t.Log(contents + "\n\n=== how it works\n" + readDocs("how it works", "") + "\n\n=== search webhook URL\n" + s)
	}
}

// Agents' instructions tell them about read_docs.
func TestDocsNote(t *testing.T) {
	if !strings.Contains(docsNote, "read_docs") {
		t.Error(docsNote)
	}
	for _, tool := range mcpTools {
		if tool["name"] == "read_docs" {
			return
		}
	}
	t.Error("no read_docs tool")
}

// read_docs works through the MCP server, without the hub.
func TestMCPReadDocs(t *testing.T) {
	res, rerr := mcpHandle(&agentClient{hub: "http://127.0.0.1:1"}, "tools/call", []byte(`{"name":"read_docs","arguments":{"topic":"schedules"}}`))
	if rerr != nil {
		t.Fatal(rerr)
	}
	r := res.(map[string]any)
	text := r["content"].([]any)[0].(map[string]any)["text"].(string)
	if r["isError"] != nil || !strings.Contains(text, "**Schedules.**") {
		t.Errorf("read_docs schedules: %v", r)
	}
}
