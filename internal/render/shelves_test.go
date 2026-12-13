package render

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestVisibleWidthSkipsEscapes(t *testing.T) {
	apc := "\033_Gf=100,i=7;QUJD\033\\"
	tmux := "\033Ptmux;\033\033_Gf=100,i=7;QUJD\033\033\\\033\\"
	for _, c := range []struct {
		in   string
		want int
	}{
		{"abc", 3},
		{"\033[1;34mab\033[0m", 2},
		{apc + "ab", 2},
		{tmux + "ab", 2},
		{"\033]0;title\007x", 1},
		{"⠇ ⡇68%", 6},
	} {
		if got := VisibleWidth(c.in); got != c.want {
			t.Errorf("VisibleWidth(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func shelfSections() []statusSection {
	block := func(title string, width, height int) statusSection {
		var body []string
		for i := 0; i < height; i++ {
			body = append(body, strings.Repeat("x", width))
		}
		return statusSection{title: title, body: body}
	}
	return []statusSection{block("A", 20, 3), block("B", 30, 2), block("C", 25, 3)}
}

func TestPackShelvesSideBySide(t *testing.T) {
	shelves := packShelves(shelfSections(), 100, false)
	if len(shelves) != 1 {
		t.Fatalf("want one shelf at 100 columns, got %d", len(shelves))
	}
	sh := shelves[0]
	if got := len(sh); got != 5 {
		t.Fatalf("shelf height %d, want 5 (top border, 3 body lines, bottom border)", got)
	}
	// Each section is a rounded panel titled in its top border; B's starts
	// after A's panel (20 columns and the border) and the gutter.
	if !strings.HasPrefix(sh[0], "╭─ A ") || !strings.HasPrefix(sh[4], "╰") {
		t.Fatalf("not a panel:\n%s", strings.Join(sh, "\n"))
	}
	if i := VisibleWidth(sh[0][:strings.Index(sh[0], "╭─ B")]); i != 20+panelChrome+len(shelfGutter) {
		t.Errorf("B panel at %d, want %d: %q", i, 20+panelChrome+len(shelfGutter), sh[0])
	}
	// B is two lines tall: padded so its bottom border lines up with A's.
	if strings.Count(sh[4], "╯") != 3 {
		t.Errorf("bottoms not level: %q", sh[4])
	}
	for _, l := range sh {
		if Width(l) > 100 || l != rstrip(l) {
			t.Errorf("line too wide or not stripped: %q", l)
		}
	}
	if got := len(packShelves(shelfSections(), 60, false)); got != 2 {
		t.Errorf("want two shelves at 60 columns, got %d", got)
	}
}

func TestRadialReportDropsGapsToFitRows(t *testing.T) {
	render := func(rows int) string {
		var b bytes.Buffer
		envs := []Envelope{claudeEnvelope(), claudeEnvelope(), claudeEnvelope()}
		if err := RenderAgentStatus(&b, envs, Options{Columns: 40, Rows: rows, Style: "radial", Now: time.Unix(now0, 0), Location: time.UTC}); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	roomy := render(0)
	if strings.HasSuffix(roomy, "\n\n") {
		t.Errorf("report ends in a blank line: %q", roomy[len(roomy)-20:])
	}
	if !strings.Contains(roomy, "\n\n") {
		t.Fatalf("want blank lines between shelves when there is room")
	}
	tight := render(strings.Count(roomy, "\n") - 1)
	if strings.Contains(tight, "\n\n") {
		t.Errorf("want no blank lines when the report would not leave a line for the prompt")
	}
}
