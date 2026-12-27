package render

// The radial view of agent-status: each account a small dial drawn in
// Braille dots, as the agent-status web page draws them. The outer ring is
// the account's fullest window of a day or more (the weekly one), the inner
// ring its fullest window under a day (the 5h one), the figure in the middle
// the fullest of all, and a tick on each ring how much of that window has
// passed: an arc ahead of its tick is spending faster than the window
// allows. Under the dial: the account, then which window is fullest and
// when it resets. Accounts of one workspace (a shared label, each with its
// handle) sit together under the workspace's name. Golden dots in the
// dial's corners are the account's unused resets (dots.go).

import (
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	dialCols  = 9  // cells; 18 Braille dots across
	dialRows  = 5  // lines; 20 dots down
	tileWidth = 13 // a dial and its gap
)

// windowHours is how long a window named like "5h", "weekly" or "7d" lasts;
// 0 when the name does not say.
func windowHours(name string) float64 {
	switch strings.ToLower(name) {
	case "daily":
		return 24
	case "weekly":
		return 24 * 7
	case "monthly":
		return 24 * 30
	}
	if len(name) < 2 {
		return 0
	}
	n, err := strconv.ParseFloat(name[:len(name)-1], 64)
	if err != nil || n <= 0 {
		return 0
	}
	switch name[len(name)-1] {
	case 'h':
		return n
	case 'd':
		return n * 24
	case 'w':
		return n * 24 * 7
	}
	return 0
}

// passedPercent is how much of a window resetting at resetsAt has passed at
// now, 0 to 100; false when the window's length or reset is unknown.
func passedPercent(window string, resetsAt any, now float64) (float64, bool) {
	h := windowHours(window)
	r, ok := asNumLoose(resetsAt)
	if h <= 0 || !ok || !finite(r.F) || r.F <= 0 {
		return 0, false
	}
	left := (r.F - now) / 3600
	if left < 0 || left > h {
		return 0, false
	}
	return 100 * (1 - left/h), true
}

// shortWindow is a window's name as it fits under a dial.
func shortWindow(name string) string {
	switch strings.ToLower(name) {
	case "daily":
		return "day"
	case "weekly":
		return "week"
	case "monthly":
		return "month"
	}
	return name
}

func clampPct(f float64) float64 { return math.Max(0, math.Min(100, f)) }

// levelCode is the ANSI colour of a fill: red from 90%, yellow from 70%.
func levelCode(used float64) int {
	switch {
	case used >= 90:
		return 31
	case used >= 70:
		return 33
	}
	return 32
}

// dial is one account's tile.
type dial struct {
	outer, inner         float64 // percent used; inner < 0 hides the ring
	outerGone, innerGone float64 // percent of the window passed; < 0 for no tick
	figure               string  // in the middle
	level                int     // ANSI colour of the figure and outer arc
	innerLevel           int
	dim                  bool     // signed out: grey all over
	label, handle        string   // the workspace's name and this login's
	foot                 string   // "5h 18m": the fullest window and its reset
	dots                 []string // unused resets: the days each has left
}

func dialOf(v accountView, now float64) dial {
	d := dial{inner: -1, outerGone: -1, innerGone: -1, level: 32, innerLevel: 32, dots: dotsOf(v.Resets, now)}
	d.label, d.handle = v.Name, ""
	if v.Account != "" && strings.HasSuffix(v.Name, " ["+v.Account+"]") {
		d.label, d.handle = strings.TrimSuffix(v.Name, " ["+v.Account+"]"), v.Account
	}
	worst, peak := -1.0, -1
	long, short, longGone, shortGone := -1.0, -1.0, -1.0, -1.0
	for i, w := range v.Windows {
		used := clampPct(w.UsedPercent.F)
		gone, ok := passedPercent(w.Window, w.ResetsAt, now)
		if !ok {
			gone = -1
		}
		if h := windowHours(w.Window); h > 0 && h < 24 {
			if used > short {
				short, shortGone = used, gone
			}
		} else if used > long {
			long, longGone = used, gone
		}
		// A tie goes to the longer window, the outer ring.
		if peak < 0 || used > worst || (used == worst && windowHours(w.Window) > windowHours(v.Windows[peak].Window)) {
			worst, peak = used, i
		}
	}
	switch {
	case long >= 0 && short >= 0:
		d.outer, d.outerGone = long, longGone
		if math.Round(short) > 0 {
			d.inner, d.innerGone, d.innerLevel = short, shortGone, levelCode(short)
		}
	case peak >= 0:
		d.outer, d.outerGone = worst, math.Max(longGone, shortGone)
	}
	if peak >= 0 {
		d.level = levelCode(worst)
		d.figure = strconv.Itoa(int(math.Round(worst)))
		if d.figure != "100" {
			d.figure += "%"
		}
		w := v.Windows[peak]
		rel, _ := resetText(w.ResetsAt, now, time.UTC)
		rel = strings.TrimPrefix(rel, "resets in ")
		if strings.HasPrefix(rel, "reset") { // unknown, or already past
			rel = ""
		}
		win := shortWindow(w.Window)
		switch win { // "wk 17h 38m" fits under a dial; "week 17h 38m" does not
		case "week":
			win = "wk"
		case "month":
			win = "mo"
		}
		d.foot = strings.TrimSpace(win + " " + rel)
	}
	if v.Credit != nil {
		// A prepaid balance (OpenRouter's): the ring is the share of the
		// credit spent, the figure the dollars left.
		if r, ok := asNumLoose(v.Credit.Get("remaining")); ok {
			left := r.F
			d.figure = dialDollars(left)
			d.foot = "$" + strconv.FormatFloat(left, 'f', 2, 64) + " left"
			d.inner, d.outerGone = -1, -1
			d.outer, d.level = 0, 32
			if t, ok := asNumLoose(v.Credit.Get("total")); ok && t.F > 0 {
				d.outer = clampPct(100 * (t.F - left) / t.F)
				// Red under a tenth left, yellow under a third.
				switch {
				case left < t.F/10:
					d.level = 31
				case left < t.F/3:
					d.level = 33
				}
			}
		}
	}
	if v.Spend != nil {
		// The balance is unknown: what the month cost, and no ring to fill.
		if m, ok := asNumLoose(v.Spend.Get("spent_month")); ok {
			d.figure = dialDollars(m.F)
			d.foot = "mo " + dollars(m.F)
		}
	}
	signedOut := v.State == "not signed in"
	if _, isErr := v.Error.(string); isErr || (peak < 0 && v.Credit == nil && (v.State == "unavailable" || v.State == "blocked")) {
		d.level = 31
		if peak < 0 {
			d.outer, d.figure = 100, "out"
		}
	}
	if signedOut && peak < 0 {
		d.dim, d.figure, d.foot = true, "", "signed out"
	}
	if d.figure == "" && !d.dim {
		d.figure = "–"
	}
	return d
}

// dialDollars is an amount in the four characters a dial has room for.
func dialDollars(v float64) string {
	switch {
	case v < 0:
		return "$0"
	case v < 99.5:
		return "$" + strconv.Itoa(int(math.Round(v)))
	case v < 999.5:
		return strconv.Itoa(int(math.Round(v)))
	}
	return "1k+"
}

// cellKind orders what a Braille cell holds; the highest decides its colour.
const (
	kindNone = iota
	kindTrack
	kindInner
	kindOuter
	kindTick
)

// drawDial is the dial's dialRows lines, each dialCols cells wide.
func (d dial) draw(color bool) []string {
	var dots [dialRows * 4][dialCols * 2]bool
	var kinds [dialRows][dialCols]int
	put := func(x, y float64, kind int) {
		ix, iy := int(math.Round(x)), int(math.Round(y))
		if ix < 0 || iy < 0 || ix >= dialCols*2 || iy >= dialRows*4 {
			return
		}
		dots[iy][ix] = true
		if c := &kinds[iy/4][ix/2]; kind > *c {
			*c = kind
		}
	}
	const cx, cy = 8.5, 9.5
	// An arc is two dots thick and the track one dotted line, so the two
	// differ even without colour.
	ring := func(r, used float64, kind int) {
		const steps = 480
		for i := 0; i < steps; i++ {
			t := float64(i) / steps
			sin, cos := math.Sin(2*math.Pi*t), math.Cos(2*math.Pi*t)
			if t*100 < used {
				put(cx+r*sin, cy-r*cos, kind)
				put(cx+(r-0.8)*sin, cy-(r-0.8)*cos, kind)
			} else if i%16 < 5 {
				put(cx+r*sin, cy-r*cos, kindTrack)
			}
		}
	}
	tick := func(r0, r1, gone float64) {
		if gone < 0 {
			return
		}
		a := 2 * math.Pi * gone / 100
		for r := r0; r <= r1; r += 0.5 {
			put(cx+r*math.Sin(a), cy-r*math.Cos(a), kindTick)
		}
	}
	ring(8.2, d.outer, kindOuter)
	tick(8.6, 9.6, d.outerGone)
	if d.inner >= 0 {
		ring(5, d.inner, kindInner)
		tick(5.4, 6.6, d.innerGone)
	}
	// The figure sits in the middle line, between the inner ring's sides.
	fig := []rune(d.figure)
	if len(fig) > 3 {
		fig = fig[:3]
	}
	figAt := (dialCols - len(fig)) / 2
	if len(fig) == 2 {
		figAt = 4 // "5%" and "$" lean on the centre like "66%"
	}
	if len(fig) == 1 {
		figAt = 4
	}
	off := "\033[0m"
	lines := make([]string, dialRows)
	for row := 0; row < dialRows; row++ {
		var b strings.Builder
		cur := ""
		set := func(code string) {
			if !color || code == cur {
				return
			}
			b.WriteString(off)
			if code != "" {
				b.WriteString(code)
			}
			cur = code
		}
		for col := 0; col < dialCols; col++ {
			if s := d.dotCell(row, col, color); s != "" {
				set("")
				b.WriteString(s)
				continue
			}
			if row == dialRows/2 && col >= figAt && col < figAt+len(fig) {
				set("\033[1;" + strconv.Itoa(d.level) + "m")
				if d.dim {
					set("\033[2m")
				}
				b.WriteRune(fig[col-figAt])
				continue
			}
			var bits rune
			for dy := 0; dy < 4; dy++ {
				for dx := 0; dx < 2; dx++ {
					if dots[row*4+dy][col*2+dx] {
						bits |= brailleBit(dx, dy)
					}
				}
			}
			if bits == 0 {
				set("")
				b.WriteByte(' ')
				continue
			}
			code := ""
			switch kinds[row][col] {
			case kindTrack:
				code = "\033[2;37m"
			case kindInner:
				code = "\033[" + strconv.Itoa(d.innerLevel) + "m"
			case kindOuter:
				code = "\033[" + strconv.Itoa(d.level) + "m"
			case kindTick:
				code = "\033[36m"
			}
			if d.dim {
				code = "\033[2;37m"
			}
			set(code)
			b.WriteRune(0x2800 + bits)
		}
		set("")
		lines[row] = b.String()
	}
	return lines
}

// brailleBit is the bit of the dot at column dx (0, 1) and row dy (0 to 3).
func brailleBit(dx, dy int) rune {
	if dy == 3 {
		return rune(0x40 << dx)
	}
	return rune(1 << (dy + 3*dx))
}

// renderRadial is a section's accounts as rows of dials.
// With graphics, the dials are kitty images (kitty.go).
func renderRadial(accounts []*Object, columns int, color bool, graphics string, now float64) string {
	off, dim, bold := "", "", ""
	if color {
		off, dim, bold = "\033[0m", "\033[2m", "\033[1m"
	}
	var dials []dial
	for _, a := range accounts {
		dials = append(dials, dialOf(accountModel(a, now), now))
	}
	// A label several handled accounts share is a workspace: its accounts
	// go together, named by their handles, the workspace once beneath.
	shared := map[string]int{}
	for _, d := range dials {
		if d.handle != "" {
			shared[d.label]++
		}
	}
	bundled := func(d dial) bool { return d.handle != "" && shared[d.label] > 1 }
	var ordered []dial
	done := map[string]bool{}
	for _, d := range dials {
		switch {
		case !bundled(d):
			ordered = append(ordered, d)
		case !done[d.label]:
			done[d.label] = true
			for _, e := range dials {
				if bundled(e) && e.label == d.label {
					ordered = append(ordered, e)
				}
			}
		}
	}
	perRow := max(1, (columns+tileWidth-dialCols)/tileWidth)
	center := func(s string, width int) string {
		s = Clip(s, width)
		left := (width - Width(s)) / 2
		return strings.Repeat(" ", left) + s + strings.Repeat(" ", width-left-Width(s))
	}
	var out []string
	for start := 0; start < len(ordered); start += perRow {
		row := ordered[start:min(len(ordered), start+perRow)]
		if start > 0 {
			out = append(out, "")
		}
		lines := make([]string, dialRows+2)
		hasBundle := false
		for i, d := range row {
			gap := "  "
			if i == 0 {
				gap = ""
			}
			pad := (tileWidth - 2 - dialCols) / 2 // the dial centred over its name
			var dl []string
			if graphics != GraphicsNone {
				var send string
				send, dl = d.drawKitty(color, graphics == GraphicsKittyTmux)
				lines[0] = send + lines[0] // sent before the row; it moves nothing
			} else {
				dl = d.draw(color)
			}
			for r, l := range dl {
				left, right := " ", " " // the cells beside the dial, where a text dot's other half goes
				if graphics == GraphicsNone {
					left, right = or2(d.dotCell(r, -1, color), left), or2(d.dotCell(r, dialCols, color), right)
				}
				lines[r] += gap + strings.Repeat(" ", pad-1) + left + l + right + strings.Repeat(" ", tileWidth-2-dialCols-pad-1)
			}
			name := d.label
			if bundled(d) {
				name, hasBundle = d.handle, true
			} else if d.handle != "" {
				name = d.handle
			}
			nameStyle := bold
			if d.dim {
				nameStyle = dim
			}
			lines[dialRows] += gap + nameStyle + center(name, tileWidth-2) + off
			lines[dialRows+1] += gap + dim + center(d.foot, tileWidth-2) + off
		}
		for _, l := range lines {
			out = append(out, rstrip(l))
		}
		if hasBundle {
			out = append(out, rstrip(bundleLine(row, bundled, dim, off)))
		}
	}
	return strings.Join(out, "\n") + "\n"
}

// bundleLine names each workspace once, under a bracket spanning its dials.
func bundleLine(row []dial, bundled func(dial) bool, dim, off string) string {
	var b strings.Builder
	for i := 0; i < len(row); {
		j := i + 1
		for bundled(row[i]) && j < len(row) && bundled(row[j]) && row[j].label == row[i].label {
			j++
		}
		width := (j-i)*tileWidth - 2
		if i > 0 {
			b.WriteString("  ")
		}
		if !bundled(row[i]) {
			b.WriteString(strings.Repeat(" ", width))
		} else {
			label := Clip(row[i].label, max(1, width-4))
			fill := width - Width(label) - 4
			left := fill / 2
			b.WriteString(dim + "╰" + strings.Repeat("─", left) + " " + label + " " + strings.Repeat("─", fill-left) + "╯" + off)
		}
		i = j
	}
	return b.String()
}
