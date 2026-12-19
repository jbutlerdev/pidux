package fsx

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Find is what Quick Open lists, and it truncates: the cap is the only thing
// standing between a 200k-file repository and a multi-megabyte response. Which
// files survive that cut used to be whatever rg's parallel walker emitted first,
// so on a large tree a file that plainly existed could be absent from the
// listing — differently on every run, with no error and no message. Sorting
// before the cut makes the truncation a prefix a person can reason about
// ("the alphabetically-first N") instead of a lottery.

func writeTree(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestFindIsSortedAndSoItsTruncationIsDeterministic(t *testing.T) {
	// Created in an order that is not the sorted order, and spread over
	// directories so a walker that visits dir-by-dir cannot pass by accident.
	dir := writeTree(t, "zeta.txt", "mid/bravo.txt", "alpha.txt", "mid/nested/echo.txt", "beta.txt")

	got, err := Find(dir, "", 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	want := []string{"alpha.txt", "beta.txt", "mid/bravo.txt", "mid/nested/echo.txt", "zeta.txt"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Find listed %v, want the paths in sorted order", got)
	}

	// The cap is what the fix is for: the same three files every time, and the
	// same three a client would get on any other machine.
	cut, err := Find(dir, "", 3)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if !reflect.DeepEqual(cut, want[:3]) {
		t.Fatalf("a capped Find returned %v, want the alphabetically-first %v", cut, want[:3])
	}
}

func TestFindGlobStillFilters(t *testing.T) {
	dir := writeTree(t, "readme.md", "src/controller.ts", "src/readme-helper.ts")
	got, err := Find(dir, "**/*[rR]*[eE]*[aA]*[dD]*[mM]*[eE]*", 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	// The IDE's Quick Open pre-filters with a case-folded in-order glob (rg has no
	// fuzzy mode); if --glob ever stopped matching that shape, Quick Open would
	// fall back to listing whole trees and silently lose files past the cap.
	if len(got) != 2 {
		t.Fatalf("glob filter returned %v, want both readme files", got)
	}
}
