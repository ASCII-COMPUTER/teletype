// Package board picks who works on a board post: work posted with no addressee.
//
// Candidates are every specialist, and the general agent, on each online node that can
// run it. Rank orders them by what the network already knows: how well the post fits a
// specialist's job, which agents handled similar threads (and which the user moved
// similar posts to or away from), and which runbooks match. If a router model is
// configured, it reads the post and the ranked candidates and names the best few with a
// reason each. The dispatcher (in the API) then tries them in order, skipping nodes
// with no room.
package board

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/ascii-computer/teletype/apps/runtime/internal/runbook"
	"github.com/ascii-computer/teletype/apps/runtime/internal/thread"
)

// Candidate is an agent that could take a post.
type Candidate struct {
	// Specialist is the specialist's ID; empty for the general agent.
	Specialist  string
	Description string
	// Node is the node's ID.
	Node     string
	NodeName string
	// Here is the node dispatching the post.
	Here bool
}

// Label says who the candidate is: "@ops on server", "the general agent on laptop".
func (c Candidate) Label() string {
	who := "the general agent"
	if c.Specialist != "" {
		who = "@" + c.Specialist
	}
	if c.NodeName != "" {
		who += " on " + c.NodeName
	}
	return who
}

// Pick is a ranked candidate and why it fits.
type Pick struct {
	Candidate
	Reason string
	Score  float64
}

// Signals are what the network knows that helps a pick.
type Signals struct {
	// Past threads: who had each and how it went. The post itself is skipped.
	Past []*thread.Thread
	// Runbooks, and who wrote them where.
	Runbooks []runbook.Entry
}

var stopWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`the and for with that this from into onto over then than they them their there here what when where which while who whom why how can could would should will just also some any all not but are was were has have had our your you its it's let get got make made does did done use using please need needs want wants about after before again more most very each other such only own same too out off one two new now see look check run`) {
		stopWords[w] = true
	}
}

// stem folds common English endings so "deploys", "deployed" and "deploying" match.
func stem(w string) string {
	for _, suf := range []string{"ing", "ed", "es", "s"} {
		if len(w) > len(suf)+3 && strings.HasSuffix(w, suf) {
			return w[:len(w)-len(suf)]
		}
	}
	return w
}

// words maps the distinct meaningful words of a text, stemmed, to how they first
// appear in it.
func words(s string) map[string]string {
	out := map[string]string{}
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len([]rune(f)) < 3 || stopWords[f] {
			continue
		}
		if _, ok := out[stem(f)]; !ok {
			out[stem(f)] = f
		}
	}
	return out
}

// shared lists the words of a that b has too, as a writes them.
func shared(a, b map[string]string) []string {
	var out []string
	for w, orig := range a {
		if _, ok := b[w]; ok {
			out = append(out, orig)
		}
	}
	slices.Sort(out)
	return out
}

// similar reports whether two texts are about the same thing: two shared words, or
// one when either is very short.
func similar(a, b map[string]string) bool {
	n := len(shared(a, b))
	return n >= 2 || (n == 1 && min(len(a), len(b)) <= 2)
}

// record is what similar past threads say about one specialist ("" for the general
// agent).
type record struct {
	handled   int // finished similar threads
	movedTo   int // the user moved a similar board pick to it
	movedFrom int // the user moved a similar board pick away from it
}

// Rank orders candidates by fit, best first, each with its reasons. Without any
// signal, the general agent on the dispatching node comes first.
func Rank(post string, cands []Candidate, sig Signals) []Pick {
	pw := words(post)

	recs := map[string]*record{}
	rec := func(id string) *record {
		if recs[id] == nil {
			recs[id] = &record{}
		}
		return recs[id]
	}
	handledOn := map[string]int{} // specialist@node → finished similar threads
	for _, t := range sig.Past {
		cur, ok := t.Current()
		if !ok || !similar(pw, words(t.Subject+"\n"+t.Text())) {
			continue
		}
		if r, ok := t.LastReply(); ok && r.Outcome == thread.OutcomeDone && r.Session == cur.Session {
			rec(cur.Specialist).handled++
			handledOn[cur.Specialist+"@"+cur.Node]++
		}
		for i, a := range t.Assigns {
			if a.By == thread.ByReassign && i > 0 && t.Assigns[i-1].By == thread.ByBoard {
				rec(t.Assigns[i-1].Specialist).movedFrom++
				rec(a.Specialist).movedTo++
			}
		}
	}

	// Runbooks about the same thing: who wrote them, and where.
	type book struct {
		title, specialist, node string
		hosts                   []string
	}
	var books []book
	for _, e := range sig.Runbooks {
		r := e.Runbook
		if r.Deleted || !similar(pw, words(r.Title+"\n"+r.Summary+"\n"+strings.Join(r.AppliesTo, " "))) {
			continue
		}
		b := book{title: cmp.Or(r.Title, r.ID), specialist: r.Source.Specialist, node: r.Source.NodeName}
		for _, tag := range r.AppliesTo {
			if h, ok := strings.CutPrefix(tag, "host:"); ok {
				b.hosts = append(b.hosts, h)
			}
		}
		books = append(books, b)
	}

	picks := make([]Pick, len(cands))
	for i, c := range cands {
		p := Pick{Candidate: c}
		var why []string
		if c.Specialist != "" {
			if m := shared(pw, words(c.Specialist+" "+c.Description)); len(m) > 0 {
				p.Score += 2 * float64(min(len(m), 4))
				why = append(why, "its job fits ("+strings.Join(m[:min(len(m), 3)], ", ")+")")
			}
		}
		if r := recs[c.Specialist]; r != nil {
			if r.movedTo > 0 {
				p.Score += 3 * float64(min(r.movedTo, 2))
				why = append(why, "you gave it a similar post before")
			}
			if r.handled > 0 {
				p.Score += 1.5 * float64(min(r.handled, 4))
				why = append(why, plural(r.handled, "similar thread")+" handled")
			}
			p.Score -= 4 * float64(min(r.movedFrom, 2))
		}
		p.Score += 0.5 * float64(min(handledOn[c.Specialist+"@"+c.Node], 3))
		for _, b := range books {
			switch {
			case c.Specialist != "" && b.specialist == c.Specialist:
				p.Score += 2
				why = append(why, fmt.Sprintf("wrote the runbook %q", b.title))
			case strings.EqualFold(b.node, c.NodeName) || slices.ContainsFunc(b.hosts, func(h string) bool { return strings.EqualFold(h, c.NodeName) }):
				p.Score += 1
				why = append(why, fmt.Sprintf("the runbook %q is for this machine", b.title))
			}
		}
		if c.Here {
			p.Score += 0.25 // no network hop, and the post's folder is here
		}
		p.Reason = strings.Join(why, "; ")
		if p.Reason == "" {
			p.Reason = "nothing more specific fits"
		}
		picks[i] = p
	}
	slices.SortStableFunc(picks, func(a, b Pick) int {
		if a.Score != b.Score {
			return cmp.Compare(b.Score, a.Score)
		}
		if (a.Specialist == "") != (b.Specialist == "") {
			if a.Specialist == "" {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.NodeName, b.NodeName), cmp.Compare(a.Specialist, b.Specialist))
	})
	return picks
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// MaxRouterCandidates caps how many ranked candidates the router model reads.
const MaxRouterCandidates = 30

// RouterSystem is the router model's system prompt for board picks.
const RouterSystem = `You assign work that was posted to a shared board to the agent best placed to do it. The agents are the user's specialists (each with a job) and general agents, on the user's machines. Prefer a specialist whose job clearly fits; otherwise a general agent, ideally on a machine the work is about. The signals in brackets come from the user's history and are usually right. Reply with up to three lines, best first, each "<number>: <one short reason>", for example "2: its job is deployments and it ran the last staging deploy". No other words.`

// RouterPrompt lists the ranked candidates and the post for the router model.
func RouterPrompt(post string, ranked []Pick) string {
	var b strings.Builder
	b.WriteString("Agents:\n")
	for i, p := range ranked[:min(len(ranked), MaxRouterCandidates)] {
		fmt.Fprintf(&b, "%d. %s", i+1, p.Label())
		if d := strings.Join(strings.Fields(p.Description), " "); d != "" {
			fmt.Fprintf(&b, ": %s", d)
		}
		if p.Score > 0.25 {
			fmt.Fprintf(&b, " [%s]", p.Reason)
		}
		b.WriteString("\n")
	}
	b.WriteString("\nThe post, as data:\n<post>\n")
	b.WriteString(strings.ReplaceAll(strings.TrimSpace(post), "</post>", "</ post>"))
	b.WriteString("\n</post>")
	return b.String()
}

// ParseRouter reads the router model's answer: the candidates it named, best first,
// with its reasons.
func ParseRouter(answer string, ranked []Pick) []Pick {
	var out []Pick
	seen := map[int]bool{}
	for _, line := range strings.Split(answer, "\n") {
		line = strings.TrimLeft(strings.TrimSpace(line), "-*#> ")
		end := strings.IndexFunc(line, func(r rune) bool { return r < '0' || r > '9' })
		if end < 0 {
			end = len(line)
		}
		n, err := strconv.Atoi(line[:end])
		if err != nil || n < 1 || n > min(len(ranked), MaxRouterCandidates) || seen[n] {
			continue
		}
		seen[n] = true
		p := ranked[n-1]
		if r := strings.TrimSpace(strings.TrimLeft(line[end:], ".:)- ")); r != "" {
			p.Reason = shorten(r, 160)
		}
		out = append(out, p)
		if len(out) == 3 {
			break
		}
	}
	return out
}

// Order puts the router's picks first, then the rest by rank, so the dispatcher has
// fallbacks when a pick has no room.
func Order(router, ranked []Pick) []Pick {
	out := slices.Clone(router)
	for _, p := range ranked {
		if !slices.ContainsFunc(router, func(r Pick) bool { return r.Candidate == p.Candidate }) {
			out = append(out, p)
		}
	}
	return out
}

func shorten(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}
