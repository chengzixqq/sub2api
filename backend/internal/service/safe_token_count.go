package service

import (
	"unicode"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer"
)

// All billing and client count endpoints share this Count-only interface.
type textTokenCounter interface {
	Count(string) (int, error)
}

// Smaller limits changed counts in the multilingual and structured-text corpus.
// Long runs use bounded BPE merges; ordinary text is passed through intact.
const maxTiktokenRunBytes = 1280

type safeTiktokenCounter struct {
	codec tokenizer.Codec
}

func newSafeTiktokenCounter(encoding tokenizer.Encoding) (textTokenCounter, error) {
	codec, err := tokenizer.Get(encoding)
	if err != nil {
		return nil, err
	}
	return safeTiktokenCounter{codec}, nil
}

func (c safeTiktokenCounter) Count(text string) (int, error) {
	if len(text) <= maxTiktokenRunBytes {
		return c.codec.Count(text)
	}

	// BPE pieces can be unbroken words, or punctuation with trailing line
	// breaks. Bound both whitespace-free runs and runs without letters or
	// numbers (including long whitespace). Keep ordinary pre-tokenization
	// boundaries intact by cutting only inside oversized runs.
	var start, afterSpace, afterAlnum, total int
	var previous string
	var previousCount int
	add := func(chunk string) error {
		if chunk != previous {
			n, err := c.codec.Count(chunk)
			if err != nil {
				return err
			}
			previous, previousCount = chunk, n
		}
		total += previousCount
		return nil
	}
	for i := 0; i < len(text); {
		r, width := utf8.DecodeRuneInString(text[i:])
		end := i + width
		if unicode.IsSpace(r) {
			afterSpace = end
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			afterAlnum = end
		}
		if end-min(afterSpace, afterAlnum) > maxTiktokenRunBytes {
			if err := add(text[start:i]); err != nil {
				return 0, err
			}
			start = i
			afterSpace, afterAlnum = max(afterSpace, i), max(afterAlnum, i)
		}
		i = end
	}
	if err := add(text[start:]); err != nil {
		return 0, err
	}
	return total, nil
}
