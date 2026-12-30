package ui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// The "Blocks" logo from logos/6-blocks.svg: six letters, three wide each.
var logoArt = []string{
	"# # # # ##  ##  #   ###",
	"# # # # # # # # #   #  ",
	"### # # # # # # #   ## ",
	"# # # # # # # # #   #  ",
	"# # ### ##  ##  ### ###",
}

const (
	logoWide  = 46 // two columns per block, five lines
	logoSmall = 23 // one column per block and two blocks per line, three lines
)

// logo draws the name to fit the width, or returns "" when there is no space.
func logo(w, h int) string {
	on := func(x, y int) bool { return y < len(logoArt) && logoArt[y][x] == '#' }
	var cell func(x, y int) string
	step := 1
	switch {
	case w >= logoWide && h >= 14:
		cell = func(x, y int) string {
			if on(x, y) {
				return "██"
			}
			return "  "
		}
	case w >= logoSmall && h >= 10:
		step = 2
		cell = func(x, y int) string {
			switch top, low := on(x, y), on(x, y+1); {
			case top && low:
				return "█"
			case top:
				return "▀"
			case low:
				return "▄"
			}
			return " "
		}
	default:
		return ""
	}
	var out []string
	for y := 0; y < len(logoArt); y += step {
		var b strings.Builder
		for letter := range 6 {
			s := ""
			for x := letter * 4; x < min(letter*4+4, len(logoArt[0])); x++ {
				s += cell(x, y)
			}
			b.WriteString(lipgloss.NewStyle().Foreground(cols[letter%4]).Render(s))
		}
		out = append(out, b.String())
	}
	return strings.Join(out, "\n")
}
