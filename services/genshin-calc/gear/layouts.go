package gear

import (
	"regexp"
	"sort"
	"strings"
)

// CommonLayouts picks the set layouts worth trying on a character: the four
// 4-piece sets most often given to it in configs (rotation database configs)
// that the pool can make, and 2+2 pairs of its three most common 2-piece
// sets. names are every name configs may use for it: the full key and the
// simulator's short names ("arlecchino", "arle").
func CommonLayouts(configs []string, names []string, pool []Piece) []Layout {
	have := map[string]map[string]bool{} // set -> slots in the pool
	for _, p := range pool {
		if have[p.Set] == nil {
			have[p.Set] = map[string]bool{}
		}
		have[p.Set][p.Slot] = true
	}
	four, two := map[string]int{}, map[string]int{}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = regexp.QuoteMeta(n)
	}
	re := regexp.MustCompile(`(?m)^[ \t]*(?:` + strings.Join(quoted, "|") + `)[ \t]+add[ \t]+set[ \t]*=[ \t]*"([a-z0-9]+)"[ \t]+count[ \t]*=[ \t]*(\d)`)
	for _, c := range configs {
		for _, m := range re.FindAllStringSubmatch(c, -1) {
			if m[2] == "4" {
				four[m[1]]++
			} else {
				two[m[1]]++
			}
		}
	}
	top := func(c map[string]int, minSlots, n int) []string {
		var sets []string
		for s := range c {
			if len(have[s]) >= minSlots {
				sets = append(sets, s)
			}
		}
		sort.Slice(sets, func(i, j int) bool { return c[sets[i]] > c[sets[j]] || c[sets[i]] == c[sets[j]] && sets[i] < sets[j] })
		if len(sets) > n {
			sets = sets[:n]
		}
		return sets
	}
	var out []Layout
	for _, s := range top(four, 4, 4) {
		out = append(out, Layout{Name: s + ":4", Need: []SetNeed{{Set: s, Count: 4}}})
	}
	twos := top(two, 2, 3)
	for i := 0; i < len(twos); i++ {
		for j := i + 1; j < len(twos); j++ {
			out = append(out, Layout{Name: twos[i] + ":2+" + twos[j] + ":2",
				Need: []SetNeed{{Set: twos[i], Count: 2}, {Set: twos[j], Count: 2}}})
		}
	}
	return out
}
