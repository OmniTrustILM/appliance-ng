package firstboot

import (
	"strings"
	"unicode/utf8"
)

const (
	clearSequence = "\x1b[H\x1b[2J"
	// brandPalette sets the console's blue to OmniTrust blue and its cyan to OmniTrust grey, with the Linux
	// console's palette sequence, so the logo shows the exact brand colours.
	brandPalette = "\x1b]P40073cf\x1b]P6b4b4b4"
	brandBlue    = "\x1b[34m"
	brandGrey    = "\x1b[36m"
	resetColour  = "\x1b[0m"
)

// logo is the OmniTrust logo, the mark and the name, as pixels: b is brand blue, g brand grey. Two pixel rows make
// one line of half blocks, so the pixels are square on a console of 8 by 16 cells.
var logo = []string{
	"     bbbbb                                                                     ",
	"   bbbbbbbbb                                                                   ",
	"   bbbbbbbbb                                                                   ",
	" g  b bbb b  g      gggg                       g bbbbbbb                       ",
	" gg   bbb   gg     g    g                           b                      b   ",
	"ggg   bbb   ggg   g      g                          b                      b   ",
	"ggg   bbb   ggg   g      g  g gg  gg   g ggg   g    b    b bb b    b  bbbb bbbb",
	"ggg   bbb   ggg   g      g  gg  gg  g  gg   g  g    b    bb   b    b b     b   ",
	"ggg   bbb   ggg   g      g  g   g   g  g    g  g    b    b    b    b b     b   ",
	"ggg         ggg   g      g  g   g   g  g    g  g    b    b    b    b  bbb  b   ",
	" ggg       ggg    g      g  g   g   g  g    g  g    b    b    b    b     b b   ",
	" gggg     gggg     g    g   g   g   g  g    g  g    b    b    b   bb     b b   ",
	"  ggggggggggg       gggg    g   g   g  g    g  g    b    b     bbb b bbbb   bbb",
	"   ggggggggg                                                                   ",
	"     ggggg                                                                     ",
	"                                                                               ",
}

// halfBlock returns the character that draws the pixels top and bottom of one cell, and their colour. A cell never
// holds two colours.
func halfBlock(top, bottom byte) (string, byte) {
	switch {
	case top == ' ' && bottom == ' ':
		return " ", ' '
	case bottom == ' ':
		return "\u2580", top
	case top == ' ':
		return "\u2584", bottom
	default:
		return "\u2588", top
	}
}

// renderLogo returns the logo in half blocks and the brand colours, without a trailing newline. It writes a colour
// sequence only when the colour changes.
func renderLogo() string {
	var b strings.Builder
	b.WriteString(brandPalette)
	var current byte
	for y := 0; y < len(logo); y += 2 {
		if y > 0 {
			b.WriteByte('\n')
		}
		for x := range len(logo[y]) {
			char, colour := halfBlock(logo[y][x], logo[y+1][x])
			if colour != ' ' && colour != current {
				if colour == 'b' {
					b.WriteString(brandBlue)
				} else {
					b.WriteString(brandGrey)
				}
				current = colour
			}
			b.WriteString(char)
		}
	}
	b.WriteString(resetColour)
	return b.String()
}

// renderScreen returns the local console screen: the logo, then the setup lines if there are any, else the
// Appliance address and the state. Lines longer than width are wrapped. It carries only public information.
func renderScreen(width int, version, hostName, nodeIP string, state State, lines []string) string {
	var b strings.Builder
	b.WriteString(clearSequence)
	b.WriteString(renderLogo())
	b.WriteString("\n\n")
	if lines == nil {
		if nodeIP == "" {
			nodeIP = "unknown"
		}
		lines = []string{
			"ILM Appliance " + version,
			"https://" + hostName + " (node " + nodeIP + ")",
			"State: " + string(state),
		}
	}
	for _, line := range lines {
		for _, part := range wrap(line, width) {
			b.WriteString(part)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// wrap splits line into parts of at most width columns, breaking after a space or a colon where it can.
func wrap(line string, width int) []string {
	var parts []string
	for width > 0 && utf8.RuneCountInString(line) > width {
		runes := []rune(line)
		cut := width
		for i := width; i > 0; i-- {
			if runes[i] == ' ' || runes[i-1] == ':' {
				cut = i
				break
			}
		}
		parts = append(parts, strings.TrimRight(string(runes[:cut]), " "))
		line = strings.TrimLeft(string(runes[cut:]), " ")
	}
	return append(parts, line)
}
