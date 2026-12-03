package service

import (
	"unicode"
	"unicode/utf8"
)

// textTokenEstimate is the streaming proxy for providers without an offline
// vocabulary and for the unbuffered suffix. We fit lexical weights on 84
// multilingual, code and structured-text samples against o200k, minimizing
// median absolute relative error on a 0.05 grid. Every fifth sorted sample
// was held out (21 samples). Scores use 200 units per token to avoid rounding
// each frame. Completing words only at boundaries makes framing immaterial.
type textTokenEstimate struct {
	units, letters, vowels, uppercase, punct, digits, spaces int
	lastLower, seen                                          bool
}

func (e *textTokenEstimate) finishWord() {
	if e.letters == 0 {
		return
	}
	if (e.letters >= 24 && (e.uppercase == 0 || e.uppercase == e.letters)) || (e.letters >= 7 && e.vowels <= 1) {
		e.units += 110 * e.letters
	} else {
		e.units += 180 + 40*max(0, e.letters-6)
	}
	e.letters, e.vowels, e.uppercase = 0, 0, 0
}

func (e *textTokenEstimate) add(text string) {
	for _, r := range text {
		e.seen = true
		lower := r >= 'a' && r <= 'z'
		upper := r >= 'A' && r <= 'Z'
		if !lower && !upper || upper && e.lastLower {
			e.finishWord()
		}
		e.lastLower = lower
		if lower || upper {
			e.letters++
			if upper {
				e.uppercase++
				r += 'a' - 'A'
			}
			switch r {
			case 'a', 'e', 'i', 'o', 'u':
				e.vowels++
			}
		}
		if r >= '0' && r <= '9' {
			if e.digits%3 == 0 {
				e.units += 200
			}
			e.digits++
		} else {
			e.digits = 0
		}
		space := unicode.IsSpace(r)
		if space {
			if e.spaces == 0 && r != ' ' || e.spaces == 1 {
				e.units += 200
			}
			e.spaces++
		} else {
			e.spaces = 0
		}
		if r < utf8.RuneSelf && !space && !lower && !upper && e.digits == 0 {
			e.punct++
		} else if e.punct > 0 {
			e.units += 65 * (e.punct + 1)
			e.punct = 0
		}
		if r >= utf8.RuneSelf && !space {
			switch {
			case r > 0xffff:
				e.units += 450
			case r >= 0x3000 && r <= 0x9fff || r >= 0xac00 && r <= 0xd7af:
				e.units += 170
			default:
				e.units += 80
			}
		}
	}
}

func (e textTokenEstimate) count() int {
	if !e.seen {
		return 0
	}
	e.finishWord()
	if e.punct > 0 {
		e.units += 65 * (e.punct + 1)
	}
	return max(1, (e.units+100)/200)
}

func estimateCalibratedText(text string) int {
	var e textTokenEstimate
	e.add(text)
	return e.count()
}
