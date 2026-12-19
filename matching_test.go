package main

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestLegacyRepeatedIDWithoutCourseNumber(t *testing.T) {
	t.Parallel()
	old := map[string]string{"T|x|x": "60", "T|x|x#2": "75"}
	gs := []grade{
		{Term: "T", ID: "x", Name: "课程", Score: "75"},
		{Term: "T", ID: "x", Name: "课程", Score: "60"},
	}
	cache, changes := diffGrades(gs, old)
	if len(changes) != 0 || len(cache) != len(gs) {
		t.Fatalf("replayed legacy grades: %v -> %v, changes %v", old, cache, changes)
	}
	for _, rows := range [][]grade{gs[:1], gs[1:], gs} {
		next, changes := diffGrades(rows, cache)
		if len(changes) != 0 || !maps.Equal(next, cache) {
			t.Fatalf("unstable migration: %v -> %v, changes %v", cache, next, changes)
		}
	}
}

// Exercise combinations of repeated attempts and courses whose numbers look
// like our cache suffixes. Once a snapshot is committed, order never matters.
func TestMatchingAcrossPermutations(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(24, 99))
	pick := func(values ...string) string { return values[rng.IntN(len(values))] }
	for range 1000 {
		gs := make([]grade, 1+rng.IntN(16))
		for i := range gs {
			gs[i] = grade{
				Term: pick("T", "U"), No: pick("A", "A", "A#2", "B", ""), Name: "课",
				ID: pick("", "", "x", "x", "y"), Score: pick("0", "58", "80", "80.0", "通过"),
			}
		}
		cache, _ := diffGrades(gs, nil)
		if len(cache) != len(gs) {
			t.Fatalf("lost rows during initialization: %#v -> %v", gs, cache)
		}
		for step := range 3 {
			rng.Shuffle(len(gs), func(i, j int) { gs[i], gs[j] = gs[j], gs[i] })
			snapshot, changes := diffGrades(gs, cache)
			if len(changes) != 0 || !maps.Equal(cache, snapshot) {
				t.Fatalf("unstable matching: %v -> %v, changes %v, rows %v", cache, snapshot, changes, gs)
			}
			index := rng.IntN(len(gs))
			gs[index].Score = fmt.Sprint(90 + step)
			next, changes := diffGrades(gs, cache)
			if len(changes) != 1 {
				t.Fatalf("wrong change count: %v -> %v, changes %v, rows %v", cache, next, changes, gs)
			}
			slices.Reverse(gs)
			reversed, _ := diffGrades(gs, cache)
			if !maps.Equal(next, reversed) {
				t.Fatalf("order changed snapshot: %v -> %v or %v", cache, next, reversed)
			}
			cache = next
		}
	}
}

func BenchmarkDiffGrades(b *testing.B) {
	for _, size := range []int{80, 2000} {
		b.Run(fmt.Sprintf("unchanged-%d", size), func(b *testing.B) {
			gs := make([]grade, size)
			for i := range gs {
				gs[i] = grade{Term: "2025-2026-1", No: fmt.Sprint(i), Name: "课程", Score: "90", ID: fmt.Sprint(30000 + i)}
			}
			old, _ := diffGrades(gs, nil)
			for b.Loop() {
				_, changes := diffGrades(gs, old)
				if len(changes) != 0 {
					b.Fatal("unstable diff")
				}
			}
		})
	}
}
