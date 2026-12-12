package dispatch

import "unicode"

// maxFieldRunes caps one alert field in the prompt. The full text stays in the bridge event.
const maxFieldRunes = 500

// Untrusted is one alert field flattened to a single line that cannot leave its fence. Control and format
// characters (newlines, bidi overrides) become a space, angle brackets become look-alikes so no field can close
// the block, and the result is capped.
func Untrusted(s string) string {
	out := make([]rune, 0, min(len(s), maxFieldRunes))
	for _, r := range s {
		if len(out) == maxFieldRunes {
			return string(out) + "…"
		}
		switch {
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.In(r, unicode.Zl, unicode.Zp):
			r = ' '
		case r == '<':
			r = '‹'
		case r == '>':
			r = '›'
		}
		out = append(out, r)
	}
	return string(out)
}
