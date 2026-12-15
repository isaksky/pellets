package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// TextProtectionReason identifies why a matched pellet reference token in free
// text is protected from automatic substitution.
type TextProtectionReason string

const (
	TextProtectionNone                    TextProtectionReason = ""
	TextProtectionMarkdownLinkDestination TextProtectionReason = "markdown_link_destination"
	TextProtectionURL                     TextProtectionReason = "url"
	TextProtectionFilePath                TextProtectionReason = "file_path"
)

// ProtectedTextSpan records a half-open byte range [Start, End) in text that
// must not be automatically rewritten.
type ProtectedTextSpan struct {
	Start  int
	End    int
	Reason TextProtectionReason
}

// ScannedPelletReference pairs a complete pellet reference match with its
// 1-based line/column position, surrounding line snippet, and protection status.
type ScannedPelletReference struct {
	PelletReferenceMatch
	Line       int
	Column     int
	Snippet    string
	Protection TextProtectionReason
}

// ComputeImportMatchID derives a deterministic, stable preview match ID from
// the transfer file digest, canonical owner key, field name, and original byte
// offset.
func ComputeImportMatchID(fileDigest, ownerKey, field string, byteOffset int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf(
		"pellets-import-match-v1\x00%s\x00%s\x00%s\x00%d",
		fileDigest, ownerKey, field, byteOffset,
	)))
	return "m_" + hex.EncodeToString(sum[:8])
}

// ScanPelletReferencesForImport finds complete source pellet references in text
// using ScanPelletReferences and annotates each match with line/column location,
// surrounding snippet, and whether it falls inside a protected URL, Markdown
// link destination, or file path. Inline code spans and fenced code blocks are
// scanned for substitution while still protecting URLs and file paths inside
// them.
func ScanPelletReferencesForImport(text string, codes []string) []ScannedPelletReference {
	raw := ScanPelletReferences(text, codes)
	if len(raw) == 0 {
		return nil
	}
	protected := FindProtectedTextSpans(text)
	results := make([]ScannedPelletReference, len(raw))
	for i, m := range raw {
		line, col, snippet := matchLocationAndSnippet(text, m.Start, m.End)
		reason := classifyMatchProtection(text, m.Start, m.End, protected)
		results[i] = ScannedPelletReference{
			PelletReferenceMatch: m,
			Line:                 line,
			Column:               col,
			Snippet:              snippet,
			Protection:           reason,
		}
	}
	return results
}

// RewritePelletReferencesOnce applies simultaneous single-pass substitutions
// keyed by match index (into matches) and returns the rewritten string. All
// unreplaced bytes, Markdown formatting, and line endings are preserved
// verbatim, and replacement output is never re-scanned.
func RewritePelletReferencesOnce(text string, matches []ScannedPelletReference, replacements map[int]string) string {
	if len(replacements) == 0 || len(matches) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	cursor := 0
	for i, m := range matches {
		rep, ok := replacements[i]
		if !ok {
			continue
		}
		if m.Start < cursor || m.End < m.Start || m.End > len(text) {
			continue
		}
		b.WriteString(text[cursor:m.Start])
		b.WriteString(rep)
		cursor = m.End
	}
	if cursor == 0 {
		return text
	}
	b.WriteString(text[cursor:])
	return b.String()
}

// UnifiedLineDiff produces a deterministic unified line diff between before and
// after with up to one line of surrounding context. It returns "" when before
// and after are identical.
func UnifiedLineDiff(before, after string) string {
	if before == after {
		return ""
	}
	oldLines := splitDiffLines(before)
	newLines := splitDiffLines(after)
	maxLen := len(oldLines)
	if len(newLines) > maxLen {
		maxLen = len(newLines)
	}

	var changed []int
	for i := 0; i < maxLen; i++ {
		var o, n string
		if i < len(oldLines) {
			o = oldLines[i]
		}
		if i < len(newLines) {
			n = newLines[i]
		}
		if o != n {
			changed = append(changed, i)
		}
	}
	if len(changed) == 0 {
		return ""
	}

	const ctxLines = 1
	type hunk struct{ start, end int }
	var hunks []hunk
	for _, idx := range changed {
		s := idx - ctxLines
		if s < 0 {
			s = 0
		}
		e := idx + ctxLines + 1
		if e > maxLen {
			e = maxLen
		}
		if len(hunks) > 0 && s <= hunks[len(hunks)-1].end {
			if e > hunks[len(hunks)-1].end {
				hunks[len(hunks)-1].end = e
			}
		} else {
			hunks = append(hunks, hunk{start: s, end: e})
		}
	}

	var b strings.Builder
	for _, h := range hunks {
		count := h.end - h.start
		if count == 1 {
			fmt.Fprintf(&b, "@@ -%d +%d @@\n", h.start+1, h.start+1)
		} else {
			fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", h.start+1, count, h.start+1, count)
		}
		for i := h.start; i < h.end; i++ {
			var o, n string
			hasOld := i < len(oldLines)
			hasNew := i < len(newLines)
			if hasOld {
				o = oldLines[i]
			}
			if hasNew {
				n = newLines[i]
			}
			if hasOld && hasNew && o == n {
				b.WriteByte(' ')
				b.WriteString(o)
				b.WriteByte('\n')
			} else {
				if hasOld {
					b.WriteByte('-')
					b.WriteString(o)
					b.WriteByte('\n')
				}
				if hasNew {
					b.WriteByte('+')
					b.WriteString(n)
					b.WriteByte('\n')
				}
			}
		}
	}
	return b.String()
}

func splitDiffLines(text string) []string {
	raw := strings.Split(text, "\n")
	// Drop a single trailing empty element caused by a terminating newline so
	// single-line texts with trailing \n display as one line.
	if len(raw) > 1 && raw[len(raw)-1] == "" {
		raw = raw[:len(raw)-1]
	}
	for i := range raw {
		raw[i] = strings.TrimSuffix(raw[i], "\r")
	}
	return raw
}

type byteSpan struct {
	start int
	end   int
}

// FindProtectedTextSpans returns all Markdown link destination spans, URL
// spans, and file path spans in text.
func FindProtectedTextSpans(text string) []ProtectedTextSpan {
	if text == "" {
		return nil
	}
	codeSpans := findMarkdownCodeRegions(text)
	mdSpans, inlineLinkDelims := findMarkdownLinkDestinations(text, codeSpans)
	spans := make([]ProtectedTextSpan, 0, len(mdSpans))
	spans = append(spans, mdSpans...)
	spans = append(spans, findURLSpans(text)...)
	spans = append(spans, findFilePathSpans(text, mdSpans, inlineLinkDelims)...)
	return spans
}

func findMarkdownCodeRegions(text string) []byteSpan {
	var regions []byteSpan

	// 1. Fenced code blocks (``` or ~~~ with 0-3 leading spaces).
	var fenced []byteSpan
	pos := 0
	for pos < len(text) {
		lineStart := pos
		lineEnd := strings.IndexByte(text[pos:], '\n')
		nextPos := len(text)
		if lineEnd >= 0 {
			lineEnd += pos
			nextPos = lineEnd + 1
		} else {
			lineEnd = len(text)
		}
		line := strings.TrimSuffix(text[lineStart:lineEnd], "\r")

		if fenceChar, fenceLen, ok := parseFenceOpen(line); ok {
			blockStart := lineStart
			blockEnd := len(text)
			scan := nextPos
			for scan < len(text) {
				cStart := scan
				cEnd := strings.IndexByte(text[scan:], '\n')
				cNext := len(text)
				if cEnd >= 0 {
					cEnd += scan
					cNext = cEnd + 1
				} else {
					cEnd = len(text)
				}
				cLine := strings.TrimSuffix(text[cStart:cEnd], "\r")
				if isFenceClose(cLine, fenceChar, fenceLen) {
					blockEnd = cNext
					scan = cNext
					break
				}
				scan = cNext
			}
			fenced = append(fenced, byteSpan{start: blockStart, end: blockEnd})
			pos = scan
			continue
		}
		pos = nextPos
	}
	regions = append(regions, fenced...)

	// 2. Inline code spans outside fenced blocks.
	i := 0
	for i < len(text) {
		if end, inside := inByteSpan(i, fenced); inside {
			i = end
			continue
		}
		if text[i] != '`' {
			i++
			continue
		}
		openStart := i
		for i < len(text) && text[i] == '`' {
			i++
		}
		ticks := i - openStart

		// Find exact matching closing run of `ticks` backticks outside fenced blocks.
		j := i
		closed := false
		for j < len(text) {
			if _, inside := inByteSpan(j, fenced); inside {
				break
			}
			if text[j] != '`' {
				j++
				continue
			}
			runStart := j
			for j < len(text) && text[j] == '`' {
				j++
			}
			if j-runStart == ticks {
				regions = append(regions, byteSpan{start: openStart, end: j})
				i = j
				closed = true
				break
			}
		}
		if !closed {
			// Unmatched backtick run is literal text; i is already past it.
		}
	}

	return regions
}

func parseFenceOpen(line string) (byte, int, bool) {
	spaces := 0
	for spaces < len(line) && spaces < 3 && line[spaces] == ' ' {
		spaces++
	}
	if spaces >= len(line) {
		return 0, 0, false
	}
	ch := line[spaces]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	j := spaces
	for j < len(line) && line[j] == ch {
		j++
	}
	count := j - spaces
	if count < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.IndexByte(line[j:], '`') >= 0 {
		return 0, 0, false
	}
	return ch, count, true
}

func isFenceClose(line string, ch byte, minCount int) bool {
	spaces := 0
	for spaces < len(line) && spaces < 3 && line[spaces] == ' ' {
		spaces++
	}
	if spaces >= len(line) || line[spaces] != ch {
		return false
	}
	j := spaces
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-spaces < minCount {
		return false
	}
	for j < len(line) {
		if line[j] != ' ' && line[j] != '\t' {
			return false
		}
		j++
	}
	return true
}

func inByteSpan(offset int, spans []byteSpan) (int, bool) {
	for _, s := range spans {
		if offset >= s.start && offset < s.end {
			return s.end, true
		}
	}
	return 0, false
}

func findMarkdownLinkDestinations(text string, codeRegions []byteSpan) ([]ProtectedTextSpan, map[int]bool) {
	var spans []ProtectedTextSpan
	var inlineLinkDelims map[int]bool

	// 1. Reference link definitions: ^[ ]{0,3}[label]: <dest> or dest
	pos := 0
	for pos < len(text) {
		lineStart := pos
		lineEnd := strings.IndexByte(text[pos:], '\n')
		nextPos := len(text)
		if lineEnd >= 0 {
			lineEnd += pos
			nextPos = lineEnd + 1
		} else {
			lineEnd = len(text)
		}
		if _, inside := inByteSpan(lineStart, codeRegions); !inside {
			if destStart, destEnd, ok := parseReferenceLinkDef(text, lineStart, lineEnd); ok {
				spans = append(spans, ProtectedTextSpan{
					Start:  destStart,
					End:    destEnd,
					Reason: TextProtectionMarkdownLinkDestination,
				})
			}
		}
		pos = nextPos
	}

	// 2. Inline links and images: [label](dest) and ![alt](dest)
	for i := 0; i < len(text); i++ {
		if end, inside := inByteSpan(i, codeRegions); inside {
			i = end - 1
			continue
		}
		if text[i] != '[' || isEscapedAt(text, i) {
			continue
		}
		closeBracket := findMatchingBracket(text, i, codeRegions)
		if closeBracket < 0 || closeBracket+1 >= len(text) || text[closeBracket+1] != '(' {
			continue
		}
		openParen := closeBracket + 1
		destStart, destEnd, closeParen, ok := parseInlineLinkDestination(text, openParen)
		if ok {
			if destStart < destEnd {
				spans = append(spans, ProtectedTextSpan{
					Start:  destStart,
					End:    destEnd,
					Reason: TextProtectionMarkdownLinkDestination,
				})
			}
			if inlineLinkDelims == nil {
				inlineLinkDelims = make(map[int]bool)
			}
			inlineLinkDelims[openParen] = true
			inlineLinkDelims[closeParen] = true
		}
	}

	return spans, inlineLinkDelims
}

func parseReferenceLinkDef(text string, lineStart, lineEnd int) (int, int, bool) {
	i := lineStart
	for spaces := 0; spaces < 3 && i < lineEnd && text[i] == ' '; spaces++ {
		i++
	}
	if i >= lineEnd || text[i] != '[' {
		return 0, 0, false
	}
	i++
	labelStart := i
	for i < lineEnd {
		if text[i] == '\\' && i+1 < lineEnd {
			i += 2
			continue
		}
		if text[i] == '[' {
			return 0, 0, false
		}
		if text[i] == ']' {
			break
		}
		i++
	}
	if i == labelStart || i+1 >= lineEnd || text[i] != ']' || text[i+1] != ':' {
		return 0, 0, false
	}
	j := i + 2
	// Skip optional spaces/tabs, and at most one newline + spaces/tabs.
	for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
		j++
	}
	if j < len(text) && text[j] == '\r' {
		j++
	}
	if j < len(text) && text[j] == '\n' {
		j++
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
	}
	if j >= len(text) || text[j] == '\n' || text[j] == '\r' {
		return 0, 0, false
	}
	if text[j] == '<' {
		start := j
		j++
		for j < len(text) && text[j] != '\n' && text[j] != '\r' {
			if text[j] == '\\' && j+1 < len(text) {
				j += 2
				continue
			}
			if text[j] == '>' {
				return start, j + 1, true
			}
			j++
		}
		return 0, 0, false
	}
	start := j
	for j < len(text) && !isWhitespaceByte(text[j]) {
		j++
	}
	if j == start {
		return 0, 0, false
	}
	return start, j, true
}

func findMatchingBracket(text string, openIdx int, codeRegions []byteSpan) int {
	depth := 1
	for i := openIdx + 1; i < len(text); i++ {
		if end, inside := inByteSpan(i, codeRegions); inside {
			i = end - 1
			continue
		}
		if text[i] == '\\' && i+1 < len(text) {
			i++
			continue
		}
		if text[i] == '[' {
			depth++
		} else if text[i] == ']' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func parseInlineLinkDestination(text string, openParen int) (int, int, int, bool) {
	i := openParen + 1
	for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	if i < len(text) && text[i] == '\r' {
		i++
	}
	if i < len(text) && text[i] == '\n' {
		i++
		for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
	}
	if i >= len(text) {
		return 0, 0, 0, false
	}
	if text[i] == ')' {
		return i, i, i, true
	}

	var destStart, destEnd int
	if text[i] == '<' {
		destStart = i
		i++
		for i < len(text) && text[i] != '\n' && text[i] != '\r' {
			if text[i] == '\\' && i+1 < len(text) {
				i += 2
				continue
			}
			if text[i] == '>' {
				destEnd = i + 1
				i++
				break
			}
			i++
		}
		if destEnd == 0 {
			return 0, 0, 0, false
		}
	} else {
		destStart = i
		parenDepth := 0
		for i < len(text) {
			c := text[i]
			if c == '\\' && i+1 < len(text) {
				i += 2
				continue
			}
			if isWhitespaceByte(c) {
				break
			}
			if c == '(' {
				parenDepth++
			} else if c == ')' {
				if parenDepth == 0 {
					break
				}
				parenDepth--
			}
			i++
		}
		destEnd = i
	}

	// Verify closing ')' (allowing optional whitespace and optional title).
	for i < len(text) && isWhitespaceByte(text[i]) {
		i++
	}
	if i < len(text) && (text[i] == '"' || text[i] == '\'' || text[i] == '(') {
		closeQuote := text[i]
		if closeQuote == '(' {
			closeQuote = ')'
		}
		i++
		for i < len(text) {
			if text[i] == '\\' && i+1 < len(text) {
				i += 2
				continue
			}
			if text[i] == closeQuote {
				i++
				break
			}
			i++
		}
		for i < len(text) && isWhitespaceByte(text[i]) {
			i++
		}
	}
	if i >= len(text) || text[i] != ')' {
		return 0, 0, 0, false
	}
	return destStart, destEnd, i, true
}

func isEscapedAt(text string, idx int) bool {
	backslashes := 0
	for i := idx - 1; i >= 0 && text[i] == '\\'; i-- {
		backslashes++
	}
	return backslashes%2 == 1
}

func findURLSpans(text string) []ProtectedTextSpan {
	var spans []ProtectedTextSpan

	// 1. scheme://...
	search := 0
	for search < len(text) {
		rel := strings.Index(text[search:], "://")
		if rel < 0 {
			break
		}
		sep := search + rel
		schemeStart := sep
		for schemeStart > 0 && isURLSchemeChar(text[schemeStart-1]) {
			schemeStart--
		}
		if schemeStart < sep && isASCIIAlpha(text[schemeStart]) &&
			(schemeStart == 0 || !isURLSchemePredecessor(text[schemeStart-1])) {
			stopAtSingleQuote := schemeStart > 0 && text[schemeStart-1] == '\''
			end := scanURLEnd(text, sep+3, stopAtSingleQuote)
			if end > sep+3 {
				spans = append(spans, ProtectedTextSpan{
					Start:  schemeStart,
					End:    end,
					Reason: TextProtectionURL,
				})
				search = end
				continue
			}
		}
		search = sep + 3
	}

	// 2. mailto:...
	search = 0
	for search < len(text) {
		rel := strings.Index(text[search:], "mailto:")
		if rel < 0 {
			break
		}
		start := search + rel
		if start == 0 || !isURLSchemePredecessor(text[start-1]) {
			stopAtSingleQuote := start > 0 && text[start-1] == '\''
			end := scanURLEnd(text, start+len("mailto:"), stopAtSingleQuote)
			if end > start+len("mailto:") {
				spans = append(spans, ProtectedTextSpan{
					Start:  start,
					End:    end,
					Reason: TextProtectionURL,
				})
				search = end
				continue
			}
		}
		search = start + len("mailto:")
	}

	// 3. SCP-style git URLs (e.g., git@github.com:org/api-7.git)
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		userStart := i
		for userStart > 0 && isSCPUserChar(text[userStart-1]) {
			userStart--
		}
		if userStart == i || (userStart > 0 && !isTokenBoundary(text[userStart-1])) {
			continue
		}
		hostEnd := i + 1
		for hostEnd < len(text) && isSCPHostChar(text[hostEnd]) {
			hostEnd++
		}
		if hostEnd <= i+1 || hostEnd >= len(text) || text[hostEnd] != ':' {
			continue
		}
		pathStart := hostEnd + 1
		stopAtSingleQuote := userStart > 0 && text[userStart-1] == '\''
		pathEnd := scanURLEnd(text, pathStart, stopAtSingleQuote)
		if pathEnd <= pathStart {
			continue
		}
		pathPart := text[pathStart:pathEnd]
		if strings.Contains(pathPart, "/") || strings.HasSuffix(pathPart, ".git") {
			spans = append(spans, ProtectedTextSpan{
				Start:  userStart,
				End:    pathEnd,
				Reason: TextProtectionURL,
			})
			i = pathEnd
		}
	}

	return spans
}

func scanURLEnd(text string, start int, stopAtSingleQuote bool) int {
	i := start
	parenDepth := 0
	bracketDepth := 0
	for i < len(text) {
		c := text[i]
		if isWhitespaceByte(c) || c == '<' || c == '>' || c == '"' || c == '`' {
			break
		}
		if c == '\'' && stopAtSingleQuote {
			break
		}
		switch c {
		case '(':
			parenDepth++
		case ')':
			if parenDepth == 0 {
				goto done
			}
			parenDepth--
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth == 0 {
				goto done
			}
			bracketDepth--
		}
		i++
	}
done:
	for i > start {
		last := text[i-1]
		if last == '.' || last == ',' || last == ';' || last == ':' || last == '!' || last == '?' {
			i--
			continue
		}
		break
	}
	return i
}

func classifyMatchProtection(_ string, start, end int, spans []ProtectedTextSpan) TextProtectionReason {
	best := TextProtectionNone
	for _, s := range spans {
		if start < s.End && end > s.Start {
			switch s.Reason {
			case TextProtectionMarkdownLinkDestination:
				return TextProtectionMarkdownLinkDestination
			case TextProtectionURL:
				best = TextProtectionURL
			case TextProtectionFilePath:
				if best == TextProtectionNone {
					best = TextProtectionFilePath
				}
			}
		}
	}
	return best
}

func findFilePathSpans(text string, mdSpans []ProtectedTextSpan, inlineLinkDelims map[int]bool) []ProtectedTextSpan {
	destSpans := mergeByteSpans(mdSpans)
	var spans []ProtectedTextSpan
	i := 0
	destIdx := 0
	for i < len(text) {
		for destIdx < len(destSpans) && destSpans[destIdx].end <= i {
			destIdx++
		}
		if destIdx < len(destSpans) && i >= destSpans[destIdx].start {
			i = destSpans[destIdx].end
			continue
		}
		if isPathHardDelimiter(text[i]) || inlineLinkDelims[i] {
			i++
			continue
		}
		runStart := i
		i++
		for i < len(text) && !isPathHardDelimiter(text[i]) && !inlineLinkDelims[i] {
			if destIdx < len(destSpans) && i >= destSpans[destIdx].start {
				break
			}
			i++
		}
		s, e := trimPathCandidate(text, runStart, i)
		if s < e && isFilePathToken(text[s:e]) {
			spans = append(spans, ProtectedTextSpan{
				Start:  s,
				End:    e,
				Reason: TextProtectionFilePath,
			})
		}
	}
	return spans
}

func mergeByteSpans(protected []ProtectedTextSpan) []byteSpan {
	if len(protected) == 0 {
		return nil
	}
	raw := make([]byteSpan, 0, len(protected))
	for _, s := range protected {
		if s.Start < s.End {
			raw = append(raw, byteSpan{start: s.Start, end: s.End})
		}
	}
	if len(raw) == 0 {
		return nil
	}
	slices.SortFunc(raw, func(a, b byteSpan) int {
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		if a.end < b.end {
			return -1
		}
		if a.end > b.end {
			return 1
		}
		return 0
	})
	merged := raw[:1]
	for _, s := range raw[1:] {
		last := &merged[len(merged)-1]
		if s.start <= last.end {
			if s.end > last.end {
				last.end = s.end
			}
		} else {
			merged = append(merged, s)
		}
	}
	return merged
}

func isPathHardDelimiter(c byte) bool {
	if isWhitespaceByte(c) {
		return true
	}
	switch c {
	case '"', '\'', '`', '<', '>', ',', ';':
		return true
	default:
		return false
	}
}

func trimPathCandidate(text string, start, end int) (int, int) {
	for start < end {
		last := text[end-1]
		if last == ':' || last == '!' || last == '?' {
			end--
			continue
		}
		if last == '.' {
			if end-start == 1 || (text[end-2] != '.' && text[end-2] != '/' && text[end-2] != '\\') {
				end--
				continue
			}
		}
		if end-start >= 2 && isMatchingOuterDelimiter(text[start:end]) {
			start++
			end--
			continue
		}
		if isLeadingOpenerUnmatched(text[start:end]) {
			start++
			continue
		}
		if isTrailingCloserUnmatched(text[start:end]) {
			end--
			continue
		}
		break
	}
	return start, end
}

func matchingCloser(open byte) byte {
	switch open {
	case '(':
		return ')'
	case '[':
		return ']'
	case '{':
		return '}'
	default:
		return 0
	}
}

func matchingOpener(close byte) byte {
	switch close {
	case ')':
		return '('
	case ']':
		return '['
	case '}':
		return '{'
	default:
		return 0
	}
}

func isMatchingOuterDelimiter(s string) bool {
	closeCh := matchingCloser(s[0])
	if closeCh == 0 || s[len(s)-1] != closeCh {
		return false
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		if s[i] == s[0] {
			depth++
		} else if s[i] == closeCh {
			depth--
			if depth == 0 {
				return i == len(s)-1
			}
		}
	}
	return false
}

func isLeadingOpenerUnmatched(s string) bool {
	closeCh := matchingCloser(s[0])
	if closeCh == 0 {
		return false
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		if s[i] == s[0] {
			depth++
		} else if s[i] == closeCh {
			depth--
			if depth == 0 {
				return false
			}
		}
	}
	return depth > 0
}

func isTrailingCloserUnmatched(s string) bool {
	closeCh := s[len(s)-1]
	openCh := matchingOpener(closeCh)
	if openCh == 0 {
		return false
	}
	depth := 0
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == closeCh {
			depth++
		} else if s[i] == openCh {
			depth--
			if depth == 0 {
				return false
			}
		}
	}
	return depth > 0
}

func isFilePathToken(tok string) bool {
	if len(tok) < 2 {
		return false
	}
	if strings.ContainsAny(tok, `/\`) {
		return true
	}
	return hasFilePathExtension(tok)
}

func hasFilePathExtension(tok string) bool {
	base := stripLineColumnSuffix(tok)
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 || dot >= len(base)-1 || base[dot-1] == '.' {
		return false
	}
	ext := base[dot+1:]
	if !isASCIIAlnum(ext[0]) {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if isASCIIAlpha(c) {
			hasAlpha = true
			continue
		}
		if (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '+' || c == '#' || c == '~' {
			continue
		}
		return false
	}
	return hasAlpha
}

func stripLineColumnSuffix(tok string) string {
	s := tok
	for range 2 {
		colon := strings.LastIndexByte(s, ':')
		if colon <= 0 || colon == len(s)-1 {
			break
		}
		allDigits := true
		for i := colon + 1; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				allDigits = false
				break
			}
		}
		if !allDigits {
			break
		}
		s = s[:colon]
	}
	return s
}

func isPathTokenDelimiter(c byte) bool {
	if isPathHardDelimiter(c) {
		return true
	}
	switch c {
	case '(', ')', '[', ']', '{', '}':
		return true
	default:
		return false
	}
}

func isTokenBoundary(c byte) bool {
	return isPathTokenDelimiter(c) || c == ':'
}

func isWhitespaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIAlnum(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9')
}

func isURLSchemeChar(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
}

func isURLSchemePredecessor(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
}

func isSCPUserChar(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
}

func isSCPHostChar(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '.' || c == '-'
}

func matchLocationAndSnippet(text string, start, end int) (line, column int, snippet string) {
	line = 1 + strings.Count(text[:start], "\n")
	lineStart := strings.LastIndexByte(text[:start], '\n') + 1
	lineEnd := strings.IndexByte(text[end:], '\n')
	if lineEnd < 0 {
		lineEnd = len(text)
	} else {
		lineEnd += end
	}
	if lineEnd > lineStart && text[lineEnd-1] == '\r' {
		lineEnd--
	}
	column = 1 + utf8.RuneCountInString(text[lineStart:start])

	lineText := text[lineStart:lineEnd]
	const maxSnippetBytes = 120
	if len(lineText) <= maxSnippetBytes {
		return line, column, lineText
	}

	relStart := start - lineStart
	relEnd := end - lineStart
	winStart := stepBackRunes(lineText, relStart, 40)
	winEnd := stepForwardRunes(lineText, relEnd, 40)
	var b strings.Builder
	if winStart > 0 {
		b.WriteString("...")
	}
	b.WriteString(lineText[winStart:winEnd])
	if winEnd < len(lineText) {
		b.WriteString("...")
	}
	return line, column, b.String()
}

func stepBackRunes(s string, idx, count int) int {
	pos := idx
	for n := 0; n < count && pos > 0; n++ {
		_, size := utf8.DecodeLastRuneInString(s[:pos])
		pos -= size
	}
	return pos
}

func stepForwardRunes(s string, idx, count int) int {
	pos := idx
	for n := 0; n < count && pos < len(s); n++ {
		_, size := utf8.DecodeRuneInString(s[pos:])
		pos += size
	}
	return pos
}
