package render

import (
	"bytes"
	"image/png"
	"os"
	"regexp"
	"strings"
	"testing"
)

var sgr = regexp.MustCompile("\033\\[[0-9;]*m")

func TestDotsOf(t *testing.T) {
	const day = 86400
	got := dotsOf([]any{nil, Float(now0 + 12.9*day), Float(now0 - 5), Float(now0 + 0.5*day), Float(now0 + 400*day)}, now0)
	if strings.Join(got, ",") != "0,12,99," {
		t.Fatalf("dots: %q", got)
	}
	if n := len(dotsOf([]any{nil, nil, nil, nil, nil, nil}, now0)); n != maxDots {
		t.Fatalf("%d dots", n)
	}
}

// An unused reset reaches the JSON document and the dial from Codex's row.
func TestCodexResetsReachTheReport(t *testing.T) {
	a := radialAccount("cis", 10, 20)
	a.Set("_display_resets", []any{Float(now0 + 9.5*86400), nil})
	view := accountModel(a, now0)
	resets := asList(view.object().Get("resets"))
	if len(resets) != 2 || asObject(resets[1]).Get("expires_at") != nil {
		t.Fatalf("resets: %v", resets)
	}
	if view := accountModel(radialAccount("cis", 10, 20), now0); view.object().Has("resets") {
		t.Fatal("an account without resets has the key")
	}

	plain := renderRadial([]*Object{a}, 80, false, GraphicsNone, now0)
	if !strings.Contains(plain, "❾") || !strings.Contains(plain, "●") {
		t.Fatalf("no dots:\n%s", plain)
	}
	coloured := renderRadial([]*Object{a}, 80, true, GraphicsNone, now0)
	bare := renderRadial([]*Object{radialAccount("cis", 10, 20)}, 80, true, GraphicsNone, now0)
	if strings.Count(coloured, "48;2;227;179;65m") != 4 { // two dots of two cells
		t.Fatalf("golden cells: %q", coloured)
	}
	// The dots take empty cells: no line gets longer than the dial's tile.
	for i, l := range strings.Split(coloured, "\n") {
		if w := Width(sgr.ReplaceAllString(l, "")); w > tileWidth-2 {
			t.Errorf("line %d is %d wide: %q", i, w, l)
		}
	}
	if strings.Contains(bare, "48;2;227") {
		t.Fatal("dots without resets")
	}
}

// The image has gold in the corners that have a dot, and only there.
func TestPngDots(t *testing.T) {
	d := dialOf(accountModel(radialAccount("cis", 100, 63), now0), now0)
	d.dots = []string{"12", "5"}
	data := d.png()
	if p := os.Getenv("DIAL_PNG"); p != "" { // to look at one
		_ = os.WriteFile(p, data, 0o600)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	gold := func(x, y int) bool {
		r, g, b, a := img.At(x, y).RGBA()
		return a>>8 > 250 && r>>8 > 220 && g>>8 > 170 && b>>8 < 80
	}
	if !gold(160, 4) || !gold(160, 176) || gold(20, 4) || gold(20, 176) {
		t.Fatal("gold in the wrong corners")
	}
}
