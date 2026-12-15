package domain

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// PelletReferenceMatch records one complete pellet reference token found in text
// using the exact source-code boundary rules.
type PelletReferenceMatch struct {
	Start     int
	End       int
	Token     string
	Reference PelletReference
}

// ScanPelletReferences finds non-overlapping complete references for the
// supplied valid project codes (canonical code and redirects), keeping byte
// offsets. Longer matching codes take precedence at the same start offset.
// Matches touching a letter, digit, underscore, or hyphen on either side are
// rejected.
func ScanPelletReferences(text string, codes []string) []PelletReferenceMatch {
	normalized := normalizeScanCodes(codes)
	if len(normalized) == 0 || text == "" {
		return nil
	}

	var matches []PelletReferenceMatch
	for offset := 0; offset < len(text); {
		if offset > 0 {
			prevRune, _ := utf8.DecodeLastRuneInString(text[:offset])
			if isReferenceAdjacent(prevRune) {
				_, width := utf8.DecodeRuneInString(text[offset:])
				offset += width
				continue
			}
		}

		matched := false
		for _, code := range normalized {
			prefixLen := len(code) + 1
			if len(text)-offset <= prefixLen {
				continue
			}
			if !strings.HasPrefix(text[offset:], code) || text[offset+len(code)] != '-' {
				continue
			}

			digitStart := offset + prefixLen
			end := digitStart
			for end < len(text) && text[end] >= '0' && text[end] <= '9' {
				end++
			}
			if end == digitStart {
				continue
			}
			if end < len(text) {
				nextRune, _ := utf8.DecodeRuneInString(text[end:])
				if isReferenceAdjacent(nextRune) {
					continue
				}
			}

			token := text[offset:end]
			reference, err := ParsePelletReference(token)
			if err != nil {
				continue
			}
			matches = append(matches, PelletReferenceMatch{
				Start:     offset,
				End:       end,
				Token:     token,
				Reference: reference,
			})
			offset = end
			matched = true
			break
		}

		if !matched {
			_, width := utf8.DecodeRuneInString(text[offset:])
			offset += width
		}
	}
	return matches
}

func normalizeScanCodes(codes []string) []string {
	if len(codes) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(codes))
	unique := make([]string, 0, len(codes))
	for _, code := range codes {
		if seen[code] || ValidateProjectCode(code) != nil {
			continue
		}
		seen[code] = true
		unique = append(unique, code)
	}
	// Try longest codes first so e.g. "api-v2-7" matches "api-v2" rather than
	// failing or truncating on "api".
	slices.SortFunc(unique, func(a, b string) int {
		if len(a) != len(b) {
			if len(a) > len(b) {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	return unique
}

func isReferenceAdjacent(r rune) bool {
	return r == '_' || r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
