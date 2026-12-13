package render

import (
	"strings"
	"testing"
	"time"
)

// A Codex-like account: a 5h window, a weekly one, a handle in its name.
func radialAccount(handle string, short, long float64) *Object {
	a := NewObject()
	a.Set("account", handle)
	a.Set("label", "Team Space")
	a.Set("signed_in", true)
	var buckets []any
	for _, w := range []struct {
		name  string
		used  float64
		reset float64
	}{{"5h", short, now0 + 3600}, {"weekly", long, now0 + 2*86400}} {
		b := NewObject()
		b.Set("_display_family", "Codex")
		b.Set("_display_window", w.name)
		b.Set("used_percent", Float(w.used))
		b.Set("resets_at", Float(w.reset))
		buckets = append(buckets, b)
	}
	a.Set("buckets", buckets)
	return a
}

// The dial puts the weekly window outside, the 5h inside, the fullest in
// the middle, and ticks at how much of each window has passed.
func TestDialOf(t *testing.T) {
	d := dialOf(accountModel(radialAccount("cis", 97, 63), now0), now0)
	if d.outer != 63 || d.inner != 97 || d.figure != "97%" || d.level != 31 || d.foot != "5h 1h" {
		t.Fatalf("dial: %+v", d)
	}
	if d.handle != "cis" || d.label != "Team Space" {
		t.Fatalf("names: %q %q", d.handle, d.label)
	}
	// 1h left of 5h: 80% passed; 2d left of 7: 5/7.
	if int(d.innerGone) != 80 || int(d.outerGone) != 71 {
		t.Fatalf("ticks: %v %v", d.innerGone, d.outerGone)
	}
}

// Without graphics, dials are Braille; a workspace's logins are named by
// handle, the workspace once under them.
func TestRenderRadial(t *testing.T) {
	out := renderRadial([]*Object{radialAccount("cis", 10, 20), radialAccount("fm", 100, 74)}, 80, false, GraphicsNone, now0)
	for _, want := range []string{"20%", "100", "cis", "fm", "week 2d", "5h 1h", "Team Space ─", "╰"} {
		if !strings.Contains(out, want) {
			t.Fatalf("lacks %q:\n%s", want, out)
		}
	}
	if !strings.ContainsRune(out, '⣿') && !strings.ContainsAny(out, "⠁⠂⠄⡀⢀") {
		t.Fatalf("no Braille:\n%s", out)
	}
}

// With kitty graphics each dial is sent once as a virtual placement and
// shown through placeholders; under tmux the codes are wrapped.
func TestRenderRadialKitty(t *testing.T) {
	out := renderRadial([]*Object{radialAccount("cis", 10, 20)}, 80, true, GraphicsKitty, now0)
	if !strings.Contains(out, "\033_Ga=T,q=2,f=100,U=1,C=1,i=") || !strings.Contains(out, ",c=9,r=5,") {
		t.Fatalf("no transmission: %q", out[:min(200, len(out))])
	}
	if !strings.Contains(out, placeholder(0, 0)) || !strings.Contains(out, placeholder(4, 8)) || strings.Contains(out, placeholder(2, 4)) {
		t.Fatal("placeholders wrong: the middle cell must hold the figure")
	}
	if !strings.Contains(out, "20%") {
		t.Fatal("no figure")
	}
	tm := renderRadial([]*Object{radialAccount("cis", 10, 20)}, 80, true, GraphicsKittyTmux, now0)
	if !strings.Contains(tm, "\033Ptmux;\033\033_Ga=T") || !strings.Contains(tm, "\033\033\\\033\\") {
		t.Fatal("not wrapped for tmux")
	}
}

// The bars view ticks each bar at how much of its window has passed.
func TestBarsPace(t *testing.T) {
	text := renderAccounts([]*Object{radialAccount("cis", 10, 20)}, 100, false, "n", now0, time.UTC, true)
	if strings.Count(text, "│") != 2 {
		t.Fatalf("pace ticks:\n%s", text)
	}
	if plain := renderAccounts([]*Object{radialAccount("cis", 10, 20)}, 100, false, "n", now0, time.UTC, false); strings.Contains(plain, "│") {
		t.Fatal("a tick without pace")
	}
}
