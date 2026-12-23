package render

// Dials as images, for terminals that speak kitty's graphics protocol
// (kitty, Ghostty), directly or from inside tmux. Each dial is a PNG shown
// through Unicode placeholders: the image is sent once as a virtual
// placement, and the cells that show it are ordinary text (U+10EEEE with
// diacritics naming the image's row and column, its id in the text colour),
// so tmux scrolls and redraws them like any text. The cells in the middle,
// where the figure goes, show text instead of the image, which leaves them
// empty.

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Graphics names how dials reach the terminal.
const (
	GraphicsNone      = ""
	GraphicsKitty     = "kitty"      // the terminal itself speaks the protocol
	GraphicsKittyTmux = "kitty-tmux" // through tmux, which passes it on
)

// DetectGraphics says whether the terminal shows kitty images: kitty or
// Ghostty, or tmux running in one with allow-passthrough on. It does not
// look at stdout; the caller decides whether its output reaches a terminal.
func DetectGraphics() string {
	kittyLike := func(s string) bool {
		s = strings.ToLower(s)
		return strings.Contains(s, "kitty") || strings.Contains(s, "ghostty")
	}
	if os.Getenv("TMUX") != "" {
		out, err := exec.Command("tmux", "display-message", "-p", "#{client_termname} #{client_termtype}").Output()
		if err != nil || !kittyLike(string(out)) {
			return GraphicsNone
		}
		pass, err := exec.Command("tmux", "show-options", "-Apv", "allow-passthrough").Output()
		if err != nil {
			return GraphicsNone
		}
		switch strings.TrimSpace(string(pass)) {
		case "on", "all":
			return GraphicsKittyTmux
		}
		return GraphicsNone
	}
	if os.Getenv("KITTY_WINDOW_ID") != "" || kittyLike(os.Getenv("TERM")) || kittyLike(os.Getenv("TERM_PROGRAM")) {
		return GraphicsKitty
	}
	return GraphicsNone
}

// diacritics are the first of kitty's row and column diacritics
// (rowcolumn-diacritics.txt): the one at index n stands for n.
var diacritics = []rune{0x0305, 0x030D, 0x030E, 0x0310, 0x0312, 0x033D, 0x033E, 0x033F, 0x0346, 0x034A, 0x034B, 0x034C}

const dialPixels = 180 // the square image's side

type rgba struct{ r, g, b, a float64 }

var (
	pngGreen  = rgba{63, 185, 80, 1}
	pngYellow = rgba{210, 153, 34, 1}
	pngRed    = rgba{248, 81, 73, 1}
	pngGrey   = rgba{139, 148, 158, 1}
	pngTrack  = rgba{139, 148, 158, 0.28}
	// A tick is a light core in a dark outline, so it shows on a light
	// terminal background as well as a dark one, over arc and track alike.
	pngTickEdge = rgba{40, 44, 52, 0.85}
	pngTickCore = rgba{246, 248, 250, 1}
)

func pngLevel(code int) rgba {
	switch code {
	case 31:
		return pngRed
	case 33:
		return pngYellow
	}
	return pngGreen
}

// png draws the dial's rings and ticks on a transparent square.
func (d dial) png() []byte {
	const s = dialPixels
	const c = s / 2.0
	// Radii in pixels: the box is 9 cells across, so a cell is s/9 wide;
	// the inner ring clears the three cells of the figure in the middle.
	type ring struct {
		r, w, used, gone float64
		col              rgba
	}
	outerCol, innerCol := pngLevel(d.level), pngLevel(d.innerLevel)
	if d.dim {
		outerCol, innerCol = pngGrey, pngGrey
	}
	rings := []ring{{78, 12, d.outer, d.outerGone, outerCol}}
	if d.inner >= 0 {
		rings = append(rings, ring{52, 10, d.inner, d.innerGone, innerCol})
	}
	img := image.NewNRGBA(image.Rect(0, 0, s, s))
	const n = 4 // samples per pixel side
	for py := 0; py < s; py++ {
		for px := 0; px < s; px++ {
			var acc rgba // premultiplied
			over := func(col rgba, cover float64) {
				a := col.a * cover
				acc.r = col.r*a + acc.r*(1-a)
				acc.g = col.g*a + acc.g*(1-a)
				acc.b = col.b*a + acc.b*(1-a)
				acc.a = a + acc.a*(1-a)
			}
			for _, g := range rings {
				var track, arc, edge, tick float64
				for sy := 0; sy < n; sy++ {
					for sx := 0; sx < n; sx++ {
						x := float64(px) + (float64(sx)+0.5)/n - c
						y := float64(py) + (float64(sy)+0.5)/n - c
						r := math.Hypot(x, y)
						if math.Abs(r-g.r) <= g.w/2 {
							t := math.Atan2(x, -y) / (2 * math.Pi)
							if t < 0 {
								t++
							}
							if t*100 < g.used {
								arc++
							} else {
								track++
							}
						}
						if g.gone >= 0 {
							a := 2 * math.Pi * g.gone / 100
							ux, uy := math.Sin(a), -math.Cos(a)
							along := x*ux + y*uy
							across := math.Abs(x*uy - y*ux)
							in := along >= g.r-g.w/2-5 && along <= g.r+g.w/2+5
							if in && across <= 1.3 {
								tick++
							}
							if along >= g.r-g.w/2-6.5 && along <= g.r+g.w/2+6.5 && across <= 2.8 {
								edge++
							}
						}
					}
				}
				over(pngTrack, track/(n*n))
				over(g.col, arc/(n*n))
				over(pngTickEdge, edge/(n*n))
				over(pngTickCore, tick/(n*n))
			}
			if acc.a > 0 {
				img.SetNRGBA(px, py, color.NRGBA{uint8(acc.r/acc.a + 0.5), uint8(acc.g/acc.a + 0.5), uint8(acc.b/acc.a + 0.5), uint8(acc.a*255 + 0.5)})
			}
		}
	}
	d.pngDots(img)
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

// kittySend is the escape codes that send a PNG as image id with a virtual
// placement of cols by rows cells, in chunks, wrapped for tmux when asked.
func kittySend(id uint32, data []byte, cols, rows int, tmux bool) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	for i := 0; i < len(enc) || i == 0; i += 4096 {
		chunk := enc[i:min(len(enc), i+4096)]
		more := 0
		if i+4096 < len(enc) {
			more = 1
		}
		ctl := "m=" + strconv.Itoa(more)
		if i == 0 {
			ctl = "a=T,q=2,f=100,U=1,C=1,i=" + strconv.FormatUint(uint64(id), 10) +
				",c=" + strconv.Itoa(cols) + ",r=" + strconv.Itoa(rows) + "," + ctl
		}
		code := "\033_G" + ctl + ";" + chunk + "\033\\"
		if tmux {
			code = "\033Ptmux;" + strings.ReplaceAll(code, "\033", "\033\033") + "\033\\"
		}
		b.WriteString(code)
	}
	return b.String()
}

// placeholder is the cell showing the image's cell at row, col.
func placeholder(row, col int) string {
	return string([]rune{0x10EEEE, diacritics[row], diacritics[col]})
}

// newImageID is an id unlikely to be one an earlier report still shows: 24
// bits, so the text colour carries all of it.
func newImageID() uint32 { return uint32(rand.Intn(1<<24-1<<16)) + 1<<16 }

// drawKitty is the codes that send the dial's image, and the dial's lines:
// placeholders, with the figure as text in the middle.
func (d dial) drawKitty(color, tmux bool) (string, []string) {
	id := newImageID()
	send := kittySend(id, d.png(), dialCols, dialRows, tmux)
	fg := "\033[38;2;" + strconv.Itoa(int(id>>16&255)) + ";" + strconv.Itoa(int(id>>8&255)) + ";" + strconv.Itoa(int(id&255)) + "m"
	fig := []rune(d.figure)
	if len(fig) > 3 {
		fig = fig[:3]
	}
	figAt := (dialCols - len(fig)) / 2
	if len(fig) < 3 {
		figAt = 4 - (len(fig)-1)/2
	}
	lines := make([]string, dialRows)
	for row := 0; row < dialRows; row++ {
		var b strings.Builder
		b.WriteString(fg)
		for col := 0; col < dialCols; col++ {
			if row == dialRows/2 && col >= figAt && col < figAt+len(fig) {
				if col == figAt {
					switch {
					case !color:
						b.WriteString("\033[39m")
					case d.dim:
						b.WriteString("\033[0;2m")
					default:
						b.WriteString("\033[0;1;" + strconv.Itoa(d.level) + "m")
					}
				}
				b.WriteRune(fig[col-figAt])
				if col == figAt+len(fig)-1 {
					b.WriteString("\033[0m" + fg)
				}
				continue
			}
			b.WriteString(placeholder(row, col))
		}
		b.WriteString("\033[39m")
		lines[row] = b.String()
	}
	return send, lines
}
