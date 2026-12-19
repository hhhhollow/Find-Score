package main

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
)

type grade struct {
	Term, No, Name, Score, Credit, ID, Usual, Final string
	Items                                           bool
}

func compareCourses(a, b grade) int {
	return cmp.Or(cmp.Compare(a.Term, b.Term), cmp.Compare(a.Name, b.Name), cmp.Compare(a.No, b.No),
		cmp.Compare(a.ID, b.ID), cmp.Compare(a.Score, b.Score), cmp.Compare(a.Credit, b.Credit))
}

func scoreKey(score string) string {
	if n, ok := number(score); ok {
		// Treat numeric spelling differences (including signed zero) as unchanged.
		return strconv.FormatFloat(n+0, 'g', -1, 64)
	}
	return score
}

func scoresEqual(a, b string) bool {
	return a == b || scoreKey(a) == scoreKey(b)
}

func (g grade) baseKey() string {
	return g.Term + "|" + cmp.Or(g.No, g.ID, g.Name)
}

func (g grade) recordKey() string {
	if g.No != "" && g.ID != "" {
		return g.Term + "|" + g.No + "|" + g.ID
	}
	return g.baseKey()
}

type gradeSlot struct {
	before, after string
}

// Rows sharing an identity can arrive in any order. Pair equal scores first,
// then pair the remaining rows deterministically so a retry has the same diff.
func matchSlots(gs []grade, group []int, old map[string]string, slots []string, result []gradeSlot) {
	if len(slots) == 0 {
		return
	}
	if len(slots) == 1 && len(group) == 1 {
		result[group[0]].before = slots[0]
		return
	}
	slices.Sort(slots)
	slices.SortFunc(group, func(i, j int) int {
		a, b := gs[i], gs[j]
		return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Score, b.Score), cmp.Compare(a.Name, b.Name))
	})
	byScore := make(map[string][]int)
	for i, key := range slots {
		score := scoreKey(old[key])
		byScore[score] = append(byScore[score], i)
	}
	var unmatched []int
	for _, i := range group {
		score := scoreKey(gs[i].Score)
		if matches := byScore[score]; len(matches) > 0 {
			result[i].before, slots[matches[0]] = slots[matches[0]], ""
			byScore[score] = matches[1:]
		} else {
			unmatched = append(unmatched, i)
		}
	}
	for _, k := range slots {
		if k != "" && len(unmatched) > 0 {
			result[unmatched[0]].before = k
			unmatched = unmatched[1:]
		}
	}
}

// Match known WIDs before assigning anonymous rows and older course-only
// cache entries. A literal course number ending in #N takes precedence.
func gradeSlots(gs []grade, old map[string]string) []gradeSlot {
	identified := map[string][]int{}
	reserved := map[string]bool{}
	for i, g := range gs {
		base := g.baseKey()
		reserved[base] = true
		if g.ID != "" {
			// Legacy duplicates without a course number stored the WID twice.
			key := base + "|" + g.ID
			reserved[key] = true
			identified[key] = append(identified[key], i)
		}
	}
	slots := map[string][]string{}
	for k := range old {
		key := k
		if i := strings.LastIndexByte(k, '#'); i >= 0 && !reserved[k] && reserved[k[:i]] {
			if n, err := strconv.Atoi(k[i+1:]); err == nil && n > 0 {
				key = k[:i]
			}
		}
		slots[key] = append(slots[key], k)
	}
	result := make([]gradeSlot, len(gs))
	for key, group := range identified {
		matchSlots(gs, group, old, slots[key], result)
		delete(slots, key)
	}
	remaining := map[string][]int{}
	for i, g := range gs {
		if result[i].before == "" {
			base := g.baseKey()
			remaining[base] = append(remaining[base], i)
		}
	}
	for base, group := range remaining {
		matchSlots(gs, group, old, slots[base], result)
	}

	// New and migrated records both need an unused key under their WID.
	counts := map[string]int{}
	for i, g := range gs {
		slot := &result[i]
		key := g.recordKey()
		if slot.before == key || strings.HasPrefix(slot.before, key+"#") {
			slot.after = slot.before
			continue
		}
		counts[key]++
		k := key
		if counts[key] > 1 {
			k += "#" + strconv.Itoa(counts[key])
		}
		for old[k] != "" || k != key && reserved[k] {
			counts[key]++
			k = key + "#" + strconv.Itoa(counts[key])
		}
		slot.after = k
	}
	return result
}

type gradeChange struct {
	grade
	previous string
}

// Most polls have one exact match per row. Only ambiguous or changed rows
// need the full matching and migration pass.
func unchanged(gs []grade, old map[string]string) bool {
	seen := make(map[string]bool, len(gs))
	for _, g := range gs {
		key := g.recordKey()
		if seen[key] || old[key] != g.Score {
			return false
		}
		seen[key] = true
	}
	return true
}

func diffGrades(gs []grade, old map[string]string) (map[string]string, []gradeChange) {
	if len(gs) <= len(old) && unchanged(gs, old) {
		return old, nil
	}
	next := make(map[string]string, len(gs))
	maps.Copy(next, old)
	var changes []gradeChange
	for i, slot := range gradeSlots(gs, old) {
		g := gs[i]
		previous, exists := old[slot.before]
		if exists && slot.before != slot.after {
			delete(next, slot.before)
		}
		if exists && scoresEqual(previous, g.Score) {
			next[slot.after] = previous
			continue
		}
		next[slot.after] = g.Score
		if old != nil {
			changes = append(changes, gradeChange{g, previous})
		}
	}
	return next, changes
}
