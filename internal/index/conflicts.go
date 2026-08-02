package index

import (
	"sort"
	"strings"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

// Conflict describes two human-confirmed claims whose scoped statements use
// opposing language. It is deliberately conservative: inferred claims never
// create a blocking conflict.
type Conflict struct {
	LeftID  string `json:"left_id"`
	RightID string `json:"right_id"`
	Scope   string `json:"scope"`
	Reason  string `json:"reason"`
}

func Conflicts(s *store.Store) ([]Conflict, error) {
	reachable, err := s.Reachable("")
	if err != nil {
		return nil, err
	}
	type claim struct {
		id    string
		value model.Claim
	}
	var claims []claim
	for id := range reachable {
		var value model.Claim
		if err := s.Get(id, &value); err != nil || value.Type != "claim" || value.Confidence.Level != "human_confirmed" {
			continue
		}
		if value.ClaimKind != "constraint" && value.ClaimKind != "decision" {
			continue
		}
		claims = append(claims, claim{id: id, value: value})
	}
	sort.Slice(claims, func(i, j int) bool { return claims[i].id < claims[j].id })
	var result []Conflict
	for i := 0; i < len(claims); i++ {
		for j := i + 1; j < len(claims); j++ {
			scope := overlappingScope(claims[i].value.Scope, claims[j].value.Scope)
			if scope == "" || !opposes(claims[i].value.Statement, claims[j].value.Statement) {
				continue
			}
			result = append(result, Conflict{LeftID: claims[i].id, RightID: claims[j].id, Scope: scope, Reason: "human-confirmed claims use opposing statements"})
		}
	}
	return result, nil
}

func overlappingScope(a, b model.Scope) string {
	for _, left := range a.Files {
		for _, right := range b.Files {
			if left == right {
				return left
			}
		}
	}
	for _, left := range a.Modules {
		for _, right := range b.Modules {
			if left == right {
				return left
			}
		}
	}
	for _, left := range a.Symbols {
		for _, right := range b.Symbols {
			if left == right {
				return left
			}
		}
	}
	return ""
}

func opposes(a, b string) bool {
	a = strings.ToLower(a)
	b = strings.ToLower(b)
	negative := func(value string) bool {
		for _, marker := range []string{"不能", "不得", "禁止", "不应", "不要", "不可", "must not", "never", "cannot", "not "} {
			if strings.Contains(value, marker) {
				return true
			}
		}
		return false
	}
	return negative(a) != negative(b) && sharedTerms(a, b) >= 2
}

func sharedTerms(a, b string) int {
	words := map[string]bool{}
	for _, word := range strings.Fields(a) {
		word = strings.Trim(word, "，。,.()[]{}:;\"")
		if len([]rune(word)) >= 2 {
			words[word] = true
		}
	}
	count := 0
	for _, word := range strings.Fields(b) {
		word = strings.Trim(word, "，。,.()[]{}:;\"")
		if words[word] {
			count++
		}
	}
	return count
}
