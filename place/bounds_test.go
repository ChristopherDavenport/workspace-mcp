package place

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// seq is n items, each made by item from its index.
func seq[T any](n int, item func(i int) T) []T {
	out := make([]T, n)
	for i := range out {
		out[i] = item(i)
	}
	return out
}

// notesOf is n made notes whose texts are "note i".
func notesOf(n int) []workspace.Note {
	return seq(n, func(i int) workspace.Note {
		return workspace.Note{Source: workspace.SourceMade, Text: "note " + strconv.Itoa(i)}
	})
}

// TestRenderBoundsItsLists pins each list a statement renders: the first listCap
// items, then "and N more omitted" for the rest, on a line of its own for a list
// of lines and inside the member's line for a list within one.
func TestRenderBoundsItsLists(t *testing.T) {
	made := workspace.SourceMade
	tests := []struct {
		name  string
		place workspace.Place
		lines int    // the lines the statement renders, the heading included
		last  string // a suffix of its last line
		has   string // a text it contains, "" for none
		not   string // a text it does not contain, "" for none
	}{
		{
			name:  "a thousand notes render twenty, then say how many are left out",
			place: workspace.Place{Notes: notesOf(1000)},
			lines: 22,
			last:  "and 980 more omitted.",
			has:   "Note [made]: note 19.",
			not:   "note 20.",
		},
		{
			name:  "twenty notes are all rendered, with no count",
			place: workspace.Place{Notes: notesOf(20)},
			lines: 21,
			last:  "note 19.",
			not:   "more omitted",
		},
		{
			name: "notes with no text are not counted",
			place: workspace.Place{Notes: seq(21, func(i int) workspace.Note {
				if i < 20 {
					return workspace.Note{Source: made, Text: ""}
				}
				return workspace.Note{Source: made, Text: "kept"}
			})},
			lines: 2,
			last:  "Note [made]: kept.",
			not:   "more omitted",
		},
		{
			name: "twenty-five ecosystems render twenty lines, then a count line",
			place: workspace.Place{Ecosystems: seq(25, func(i int) workspace.Ecosystem {
				return workspace.Ecosystem{Name: "e" + strconv.Itoa(i), Source: made}
			})},
			lines: 22,
			last:  "and 5 more omitted.",
			has:   "Ecosystem e19 [made]: offline no.",
			not:   "e20",
		},
		{
			name: "twenty-five toolchains render twenty, then a count line",
			place: workspace.Place{Toolchains: seq(25, func(i int) workspace.Toolchain {
				return workspace.Toolchain{Source: workspace.SourceObserved, Name: "t" + strconv.Itoa(i), Version: "1"}
			})},
			lines: 3,
			last:  "and 5 more omitted.",
			has:   "Toolchains [observed]: t0 1; ",
			not:   "t20",
		},
		{
			name: "twenty-five mounts, with the count inside their line",
			place: workspace.Place{Files: &workspace.Files{Source: made, Mounts: seq(25, func(i int) workspace.Mount {
				return workspace.Mount{Path: "/m" + strconv.Itoa(i), Access: workspace.AccessRW, Role: workspace.RoleProject}
			})}},
			lines: 2,
			last:  "/m19 (rw, project), and 5 more omitted.",
		},
		{
			name: "twenty-five secret names, with the count inside their line",
			place: workspace.Place{Secrets: &workspace.Secrets{Source: made, Names: seq(25, func(i int) string {
				return "S" + strconv.Itoa(i)
			})}},
			lines: 2,
			last:  "S19, and 5 more omitted; the values are not shown.",
		},
		{
			name: "twenty-five hosts, with the count inside their line",
			place: workspace.Place{Network: &workspace.Network{Source: made, Mode: workspace.NetworkAllow, Hosts: seq(25, func(i int) string {
				return "h" + strconv.Itoa(i)
			})}},
			lines: 2,
			last:  "h19, and 5 more omitted; nothing else is reachable.",
		},
		{
			name: "twenty-five environment variable names, with the count inside their line",
			place: workspace.Place{Ecosystems: []workspace.Ecosystem{{Name: "go", Source: made, Env: seq(25, func(i int) string {
				return "V" + strconv.Itoa(i)
			})}}},
			lines: 2,
			last:  "sets V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, V16, V17, V18, V19, and 5 more omitted; offline no.",
		},
		{
			name: "twenty-five caches, with the count inside their line",
			place: workspace.Place{Ecosystems: []workspace.Ecosystem{{Name: "go", Source: made, Caches: seq(25, func(i int) workspace.Cache {
				return workspace.Cache{Path: "/c" + strconv.Itoa(i), Access: workspace.AccessRW}
			})}}},
			lines: 2,
			last:  "/c19 (rw), and 5 more omitted; offline no.",
		},
		{
			name:  "a list of exactly twenty is not counted",
			place: workspace.Place{Secrets: &workspace.Secrets{Source: made, Names: seq(20, func(i int) string { return "S" + strconv.Itoa(i) })}},
			lines: 2,
			last:  "S19; the values are not shown.",
			not:   "more omitted",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Render(tt.place)
			lines := strings.Split(got, "\n")
			if len(lines) != tt.lines {
				t.Errorf("Render has %d lines, want %d:\n%s", len(lines), tt.lines, got)
			}
			if last := lines[len(lines)-1]; !strings.HasSuffix(last, tt.last) {
				t.Errorf("last line = %q, want it to end with %q", last, tt.last)
			}
			if tt.has != "" && !strings.Contains(got, tt.has) {
				t.Errorf("Render does not contain %q:\n%s", tt.has, got)
			}
			if tt.not != "" && strings.Contains(got, tt.not) {
				t.Errorf("Render contains %q, want it left out:\n%s", tt.not, got)
			}
		})
	}
}

// TestRenderKeepsTheLinesAfterOneThatDoesNotFit pins the cap's skip: a line too
// long for the budget is left out, the short lines after it still render, and
// cutLine says so once.
func TestRenderKeepsTheLinesAfterOneThatDoesNotFit(t *testing.T) {
	huge := workspace.Ecosystem{
		Name:   "go",
		Source: workspace.SourceMade,
		Caches: seq(20, func(int) workspace.Cache {
			return workspace.Cache{Path: "/" + strings.Repeat("a", 199), Access: workspace.AccessRW}
		}),
		Env: seq(20, func(int) string { return strings.Repeat("V", 200) }),
	}
	place := workspace.Place{
		Ecosystems: []workspace.Ecosystem{huge},
		Toolchains: []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "go", Version: "go1.26.12"}},
		Notes:      []workspace.Note{{Source: workspace.SourceMade, Text: "Run make check."}},
	}
	got := Render(place)
	if n := len(got); n > maxBytes {
		t.Errorf("Render is %d bytes, more than the %d cap", n, maxBytes)
	}
	want := heading + "\nToolchains [observed]: go go1.26.12.\nNote [made]: Run make check.\n" + cutLine
	if got != want {
		t.Errorf("Render:\n%s\nwant:\n%s", got, want)
	}
}

// TestRenderCutsTheTextAtAWholeLine pins the whole statement's cap: a text longer
// than maxBytes keeps the lines that fit and ends with cutLine, and a shorter one
// is not cut at all.
func TestRenderCutsTheTextAtAWholeLine(t *testing.T) {
	long := "/" + strings.Repeat("a", 190)
	big := workspace.Place{Ecosystems: seq(3, func(e int) workspace.Ecosystem {
		return workspace.Ecosystem{
			Name:   fmt.Sprintf("big%d", e),
			Source: workspace.SourceMade,
			Caches: seq(20, func(i int) workspace.Cache {
				return workspace.Cache{Path: long + strconv.Itoa(i), Access: workspace.AccessRW}
			}),
			Env: seq(20, func(i int) string { return "V" + strconv.Itoa(i) }),
		}
	})}
	tests := []struct {
		name  string
		place workspace.Place
		cut   bool
	}{
		{"a statement over the cap is cut and says so", big, true},
		{"a short statement is not cut", workspace.Place{Notes: notesOf(3)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Render(tt.place)
			if n := len(got); n > maxBytes {
				t.Errorf("Render is %d bytes, more than the %d cap", n, maxBytes)
			}
			lines := strings.Split(got, "\n")
			if cut := lines[len(lines)-1] == cutLine; cut != tt.cut {
				t.Errorf("Render cut = %v, want %v; last line %q", cut, tt.cut, lines[len(lines)-1])
			}
			for i, l := range lines[:len(lines)-1] {
				if tt.cut && i == 0 && l != heading {
					t.Errorf("the first line is %q, want the heading", l)
				}
			}
		})
	}
}
