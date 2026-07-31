package discovery

import (
	"container/heap"
	"regexp"
	"strings"
)

// DefaultQuestionBudget is the default global top-K for the SpecialCaseScanner.
const DefaultQuestionBudget = 50

// MarkerKind enumerates the recognized special-case markers.
type MarkerKind string

const (
	MarkerHACK   MarkerKind = "hack"
	MarkerLEGACY MarkerKind = "legacy"
	MarkerCOMPAT MarkerKind = "compat"
	MarkerFIXME  MarkerKind = "fixme"
	MarkerTODO   MarkerKind = "todo"
)

// RiskPriority returns the risk tier used by the global top-K question heap.
// Higher number = higher priority.
func RiskPriority(kind MarkerKind) int {
	switch kind {
	case MarkerHACK:
		return 4
	case MarkerLEGACY, MarkerCOMPAT:
		return 3
	case MarkerFIXME:
		return 2
	case MarkerTODO:
		return 1
	}
	return 0
}

// QuestionRisk translates priority to the model Question.Risk string.
func QuestionRisk(priority int) string {
	switch {
	case priority >= 4:
		return "high"
	case priority == 3:
		return "medium"
	case priority == 2:
		return "low"
	}
	return "low"
}

// TODO risk keywords — any TODO line matching is promoted to medium-risk question.
var todoRiskKeywords = []string{
	"compatib", "data.loss", "security", "inject", "auth", "leak", "race",
	"deadlock", "panic", "crash", "retry", "timeout", "data.corrupt",
	"privacy", "gdpr", "pii", "credit.card", "ssn", "password", "secret",
	"token", "key.leak", "xss", "sqli", "csrf", "deserial", "overflow",
	"integer.overflow", "buffer.overflow", "rce", "command.inject",
	"path.traversal", "open.redirect", "ssrf", "xxe", "dos",
	"denial.of.service", "memory.leak", "segfault",
}

// TODOQuestionPromoted reports whether line content promotes a plain TODO to
// a medium-risk question (priority 3).
func TODOQuestionPromoted(line string) bool {
	l := stringsToLower(line)
	for _, kw := range todoRiskKeywords {
		if containsRegexFold(l, kw) {
			return true
		}
	}
	return false
}

// ComparableCandidate is the subset of fields used by better() and topKHeap.
// CandidateObject already embeds these pieces via Claim/Question/Evidence.
// We expose helpers that extract the sort key.
type candidateSortKey struct {
	RiskPriority int
	Path         string
	Line         int
	LogicalKey   string
}

// CandidateKey returns the sort key for a CandidateObject. The candidate
// must be a question or contain enough information to derive the key.
func CandidateKey(c *CandidateObject) candidateSortKey {
	k := candidateSortKey{LogicalKey: c.LogicalKey}
	if c.Question != nil {
		// Map risk string back to priority.
		switch c.Question.Risk {
		case "high":
			k.RiskPriority = 4
		case "medium":
			k.RiskPriority = 3
		case "low":
			k.RiskPriority = 2
		default:
			k.RiskPriority = 1
		}
	}
	// Populate Path and Line from the first Evidence's source if available.
	if c.Question != nil {
		// Line remains 0 unless scanner populated Candidate.Line via the
		// dedicated LineForHeap field. Fallback path: use scope from Question.
		if len(c.Question.Scope.Files) > 0 {
			k.Path = c.Question.Scope.Files[0]
		}
	}
	// CandidateObject.LineForHeap overrides.
	if c._testLine > 0 {
		k.Line = c._testLine
	}
	if c._testPath != "" {
		k.Path = c._testPath
	}
	if c._testPriority > 0 {
		k.RiskPriority = c._testPriority
	}
	return k
}

// Better returns true iff a is STRICTLY BETTER (should be kept before b)
// according to the global ordering:
//
//	risk DESC, path ASC, line ASC, logical_key ASC
func Better(a, b CandidateObject) bool {
	ka := CandidateKey(&a)
	kb := CandidateKey(&b)
	if ka.RiskPriority != kb.RiskPriority {
		return ka.RiskPriority > kb.RiskPriority
	}
	if ka.Path != kb.Path {
		return ka.Path < kb.Path
	}
	if ka.Line != kb.Line {
		return ka.Line < kb.Line
	}
	return ka.LogicalKey < kb.LogicalKey
}

// TopKHeap implements heap.Interface with the invariant that heap[0] is the
// WORST candidate in the current top-K (worst = Better(x, heap[0]) false for
// any x in the heap). Replacement happens iff Better(cand, heap[0]).
type TopKHeap struct {
	K     int
	Items []CandidateObject
}

// Len implements heap.Interface.
func (h *TopKHeap) Len() int { return len(h.Items) }

// Less reports whether heap[i] is WORSE than heap[j] (root = worst).
// Less(i,j) true → i comes above j in the heap (pop root first).
// Worst means Better(Items[j], Items[i]) → j is better → i is worse → Less(i,j) true.
func (h *TopKHeap) Less(i, j int) bool {
	return Better(h.Items[j], h.Items[i])
}

// Swap swaps two items.
func (h *TopKHeap) Swap(i, j int) { h.Items[i], h.Items[j] = h.Items[j], h.Items[i] }

// Push appends (heap.Interface contract).
func (h *TopKHeap) Push(x any) { h.Items = append(h.Items, x.(CandidateObject)) }

// Pop removes last item.
func (h *TopKHeap) Pop() any {
	old := h.Items
	n := len(old)
	x := old[n-1]
	h.Items = old[:n-1]
	return x
}

// Offer inserts c into the top-K heap using the Better(root) rule.
// Returns true if c entered the heap. Safe for nil K; treat K=0 as no-op.
func (h *TopKHeap) Offer(c CandidateObject) bool {
	if h.K <= 0 {
		return false
	}
	if h.Len() < h.K {
		heap.Push(h, c)
		return true
	}
	if Better(c, h.Items[0]) {
		heap.Pop(h)
		heap.Push(h, c)
		return true
	}
	return false
}

// Snapshot returns a sorted slice of the current top-K with BEST FIRST.
// The returned slice is a copy.
func (h *TopKHeap) Snapshot() []CandidateObject {
	out := make([]CandidateObject, len(h.Items))
	copy(out, h.Items)
	// Sort with Best first.
	sortCandidatesBestFirst(out)
	return out
}

func sortCandidatesBestFirst(in []CandidateObject) {
	// Simple insertion sort; K is tiny (<=50).
	for i := 1; i < len(in); i++ {
		for j := i; j > 0 && Better(in[j], in[j-1]); j-- {
			in[j], in[j-1] = in[j-1], in[j]
		}
	}
}

func stringsToLower(s string) string { return strings.ToLower(s) }

func containsRegexFold(s, kw string) bool {
	// kw is already lowercase in callers; match literal; compile once inlined simple contains (very small word boundaries? Just strings.Contains with a dot/space ascii fallback then regex if kw has metacharacters
	re := "(?i)" + kw
	rx, err := regexp.Compile(re)
	if err != nil {
		return strings.Contains(s, kw)
	}
	return rx.MatchString(s)
}
