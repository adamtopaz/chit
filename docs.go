package main

import (
	_ "embed"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// read_docs: chit's documentation for its agents. It's the README, built into
// the program, so it describes the version of chit the agent's tools come
// from, and it's read by topic: its sections and subsections, and the topics
// in them (the bullets that start with a bold lead, such as "**Pages.**"), so
// an agent reads what it needs rather than all of it.

//go:embed README.md
var readme string

// docTopic is a part of the documentation an agent can read by name.
type docTopic struct {
	title  string
	level  int // the heading's level, or 0 for a bullet topic
	parent int // the section it's in, or -1
	text   string
	own    []string // its paragraphs outside its topics and subsections, for search
}

// docs is the documentation, in topics, in order.
var docs = parseDocs(readme)

var (
	headingRe = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)
	bulletRe  = regexp.MustCompile(`^- \*\*(.+?)\*\*`)
)

func parseDocs(src string) []docTopic {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	type mark struct {
		kind  byte // 'h' heading, 'b' bullet, 'p' other text, 'c' code, '-' blank
		level int
		title string
	}
	// Mark each line, minding code blocks, whose lines are never headings
	// or bullets.
	marks := make([]mark, len(lines))
	fence := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~"):
			fence = !fence
			marks[i] = mark{kind: 'c'}
		case fence:
			marks[i] = mark{kind: 'c'}
		case t == "":
			marks[i] = mark{kind: '-'}
		default:
			if m := headingRe.FindStringSubmatch(l); m != nil {
				marks[i] = mark{kind: 'h', level: len(m[1]), title: m[2]}
			} else if m := bulletRe.FindStringSubmatch(l); m != nil {
				marks[i] = mark{kind: 'b', title: strings.TrimRight(strings.TrimSpace(m[1]), ".:,")}
			} else {
				marks[i] = mark{kind: 'p'}
			}
		}
	}
	join := func(from, to int) string { return strings.Trim(strings.Join(lines[from:to], "\n"), "\n") }
	// paragraphs splits lines into paragraphs at blank lines outside code.
	paragraphs := func(idx []int) []string {
		var out []string
		var cur []string
		flush := func() {
			if s := strings.Trim(strings.Join(cur, "\n"), "\n "); s != "" {
				out = append(out, s)
			}
			cur = nil
		}
		for _, i := range idx {
			if marks[i].kind == '-' {
				flush()
				continue
			}
			cur = append(cur, lines[i])
		}
		flush()
		return out
	}

	var topics []docTopic
	var stack []int // the open sections, outermost first
	for i := 0; i < len(lines); i++ {
		switch marks[i].kind {
		case 'h':
			lv := marks[i].level
			for len(stack) > 0 && topics[stack[len(stack)-1]].level >= lv {
				stack = stack[:len(stack)-1]
			}
			parent := -1
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			// A section runs to the next heading of its level or higher; the
			// document's title, to its first heading.
			end := i + 1
			for end < len(lines) && !(marks[end].kind == 'h' && (marks[end].level <= lv || lv == 1)) {
				end++
			}
			// Its own paragraphs: up to its first subsection, not in topics.
			var own []int
			in := false
			for j := i + 1; j < len(lines) && marks[j].kind != 'h'; j++ {
				switch marks[j].kind {
				case 'b':
					in = true
				case 'p':
					if !strings.HasPrefix(lines[j], " ") {
						in = false
					}
				}
				if !in {
					own = append(own, j)
				}
			}
			title := marks[i].title
			if lv == 1 {
				title = "Introduction"
			}
			topics = append(topics, docTopic{title: title, level: lv, parent: parent, text: join(i, end), own: paragraphs(own)})
			stack = append(stack, len(topics)-1)
		case 'b':
			// A topic runs to the next line that starts at the margin.
			end := i + 1
			for end < len(lines) {
				k := marks[end].kind
				if k == 'h' || k == 'b' || (k == 'p' && !strings.HasPrefix(lines[end], " ")) {
					break
				}
				end++
			}
			parent := -1
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			text := join(i, end)
			var idx []int
			for j := i; j < end; j++ {
				idx = append(idx, j)
			}
			topics = append(topics, docTopic{title: marks[i].title, parent: parent, text: text, own: paragraphs(idx)})
		}
	}
	return topics
}

// docNorm is a title or query as matched: lowercase, without code marks
// or punctuation at its ends.
func docNorm(s string) string {
	s = strings.ToLower(strings.NewReplacer("`", "", "*", "").Replace(s))
	return strings.Trim(strings.Join(strings.Fields(s), " "), ".:,;!?'\"")
}

// docPath names a topic with the sections it's in, such as
// "How it works › Pages".
func docPath(i int) string {
	var parts []string
	for ; i >= 0; i = docs[i].parent {
		if docs[i].level != 1 {
			parts = append([]string{docs[i].title}, parts...)
		}
	}
	if len(parts) == 0 {
		return docs[0].title
	}
	return strings.Join(parts, " › ")
}

// maxDocSection is the longest section read_docs returns whole; a longer one
// comes as its topics, to read one by one.
const maxDocSection = 8000

// maxDocSearch bounds the passages a search returns.
const maxDocSearch = 6000

func readDocs(topic, search string) string {
	topic, search = strings.TrimSpace(topic), strings.TrimSpace(search)
	switch {
	case search != "":
		return searchDocs(search)
	case topic == "":
		return docsContents()
	case docNorm(topic) == "all":
		return readme
	}
	q := docNorm(topic)
	var exact, prefix, within []int
	for i, t := range docs {
		n := docNorm(t.title)
		switch {
		case n == q || docNorm(docPath(i)) == q:
			exact = append(exact, i)
		case strings.HasPrefix(n, q):
			prefix = append(prefix, i)
		case strings.Contains(n, q):
			within = append(within, i)
		}
	}
	for _, found := range [][]int{exact, prefix, within} {
		if len(found) == 0 {
			continue
		}
		out := docTopicText(found[0])
		if len(found) > 1 {
			var also []string
			for _, i := range found[1:] {
				also = append(also, docPath(i))
			}
			out += "\n\n(Other topics match too: " + strings.Join(also, "; ") + ".)"
		}
		return out
	}
	return fmt.Sprintf("No topic is called %q. Searching for it instead:\n\n%s", topic, searchDocs(topic))
}

func docTopicText(i int) string {
	t := docs[i]
	head := ""
	if t.level == 0 {
		head = "(" + docPath(i) + ")\n\n"
	} else if t.parent >= 0 && docs[t.parent].level != 1 {
		head = "(In " + docPath(t.parent) + ")\n\n"
	}
	if t.level == 0 || len(t.text) <= maxDocSection {
		return head + t.text
	}
	// Too long to read at once: its own text, and its topics to read next.
	var subs []string
	for j := range docs {
		if docs[j].parent == i {
			subs = append(subs, docs[j].title)
		}
	}
	own := strings.Join(t.own, "\n\n")
	if own != "" {
		own += "\n\n"
	}
	return head + own + fmt.Sprintf("This section is long; read its topics one by one with read_docs: %s.", strings.Join(subs, "; "))
}

func docsContents() string {
	var b strings.Builder
	fmt.Fprintf(&b, "chit's documentation, for chit %s, by topic. It's written for the human, so \"you\" means them. "+
		"Call read_docs with a topic (its name, or the start of it) to read it, or with search to find the passages that have some words; topic all is everything, which is long.\n\n", version)
	for i, t := range docs {
		if t.level == 0 {
			continue
		}
		indent := strings.Repeat("  ", max(t.level-2, 0))
		b.WriteString(indent + t.title + "\n")
		var subs []string
		for j := i + 1; j < len(docs) && docs[j].level == 0; j++ {
			subs = append(subs, docs[j].title)
		}
		if len(subs) > 0 {
			b.WriteString(indent + "  topics: " + strings.Join(subs, " · ") + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// docWords splits text into lowercase words.
func docWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
}

// docStop are words too common to search for.
var docStop = map[string]bool{}

func init() {
	for _, w := range strings.Fields("a an and are as at be by can do does for from has have how i if in into is it its me my no not of on or so that the then there this to was what when where which who why will with you your") {
		docStop[w] = true
	}
}

// docStem cuts a word to the start that its forms share, loosely: pages and
// page, scheduling and schedules.
func docStem(w string) string {
	for _, suf := range []string{"ing", "ed", "es", "s"} {
		if strings.HasSuffix(w, suf) && len(w)-len(suf) >= 4 {
			return w[:len(w)-len(suf)]
		}
	}
	return w
}

// docMatches says which of the words (stems) start a word of s.
func docMatches(s string, stems []string) []bool {
	got := make([]bool, len(stems))
	for _, w := range docWords(s) {
		for k, q := range stems {
			if !got[k] && strings.HasPrefix(w, q) {
				got[k] = true
			}
		}
	}
	return got
}

// searchDocs finds the topics that best match the words (rarer words count
// for more, and words in a topic's name more still), and returns their
// passages that match best.
func searchDocs(query string) string {
	var stems []string
	seen := map[string]bool{}
	for _, w := range docWords(query) {
		if docStop[w] || len(w) < 2 {
			continue
		}
		if w = docStem(w); !seen[w] {
			seen[w] = true
			stems = append(stems, w)
		}
	}
	if len(stems) == 0 {
		return docsContents()
	}
	// How rare each word is, among the topics.
	in := make([][]bool, len(docs))
	df := make([]int, len(stems))
	for i, t := range docs {
		in[i] = docMatches(t.title+"\n"+strings.Join(t.own, "\n"), stems)
		for k, ok := range in[i] {
			if ok {
				df[k]++
			}
		}
	}
	weight := make([]float64, len(stems))
	for k := range stems {
		if df[k] > 0 {
			weight[k] = math.Log(1 + float64(len(docs))/float64(df[k]))
		}
	}
	score := func(got []bool) (sc float64, all bool) {
		all = true
		for k, ok := range got {
			if ok {
				sc += weight[k]
			} else {
				all = false
			}
		}
		return sc, all
	}
	type hit struct {
		i     int
		score float64
		ps    []string
	}
	var hits []hit
	anyAll := false
	for i, t := range docs {
		sc, all := score(in[i])
		if sc == 0 {
			continue
		}
		anyAll = anyAll || all
		title, _ := score(docMatches(t.title, stems))
		h := hit{i: i, score: sc + title/2}
		// Its passages that match best.
		best := 0.0
		scores := make([]float64, len(t.own))
		for j, p := range t.own {
			scores[j], _ = score(docMatches(p, stems))
			best = math.Max(best, scores[j])
		}
		for j, p := range t.own {
			if best == 0 || scores[j] >= best*0.75 {
				h.ps = append(h.ps, p)
			}
		}
		hits = append(hits, h)
	}
	if len(hits) == 0 {
		return fmt.Sprintf("Nothing in chit's documentation matches %q. Call read_docs without arguments for its topics.", query)
	}
	sort.SliceStable(hits, func(a, b int) bool { return hits[a].score > hits[b].score })
	var b strings.Builder
	if !anyAll {
		fmt.Fprintf(&b, "(No topic has all of %q; these match best.)\n\n", query)
	}
	var more []string
	shown := 0
	for _, h := range hits {
		if h.score < hits[0].score*0.6 {
			break
		}
		part := "## " + docPath(h.i) + "\n\n" + strings.Join(h.ps, "\n\n") + "\n\n"
		// Past the bound, the rest are named, to read by topic.
		if len(more) > 0 || shown == 5 || shown > 0 && b.Len()+len(part) > maxDocSearch {
			more = append(more, docPath(h.i))
			continue
		}
		b.WriteString(part)
		shown++
	}
	out := strings.TrimRight(b.String(), "\n")
	if len(more) > 0 {
		if len(more) > 8 {
			more = more[:8]
		}
		out += "\n\n(Other topics that match: " + strings.Join(more, "; ") + ". Read them with read_docs and a topic.)"
	}
	return out
}

// docsNote tells an agent about read_docs, in its instructions.
const docsNote = "For how chit works (wake rules, boards, schedules, pages, webhooks, settings and the rest), read its documentation with read_docs: without arguments it lists the topics."
