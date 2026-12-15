package domain

import (
	"strings"
	"testing"
)

func TestScanPelletReferencesForImportProtectionAndCode(t *testing.T) {
	t.Parallel()

	text := strings.Join([]string{
		"After svc-42, run `pl show api-51` and `pl export api-7.sqlite --pellet api-7`.",
		"See [api-7 details](https://example.com/issues/api-7) and [svc-42 doc](docs/svc-42.md).",
		"Image ![api-7 diagram](images/api-7.png) and ref [api-51][r1].",
		"[r1]: https://example.com/r/api-51",
		"URL https://example.com/api-7?x=svc-42#api-51 and <https://example.com/api-7> and git@github.com:org/api-7.git.",
		"Paths: /tmp/api-7, ./svc-42, docs/api-51.md, api-7/main.go, C:\\work\\api-7\\file.go, api-42.json.",
		"Punctuation: (api-7), [svc-42], \"api-51\", 'api-7', api-7., api-7, api-7: api-7; api-7! api-7?.",
		"Invalid/adjacent: api-70, other-api-7, api-7-test, x_api-7, api-7_x, api-0, api-07, API-7, other-7.",
		"```sh",
		"pl show api-51",
		"curl https://example.com/api-7",
		"cat docs/api-7.md",
		"```",
	}, "\n")

	matches := ScanPelletReferencesForImport(text, []string{"api", "svc"})

	type wantMatch struct {
		token      string
		protection TextProtectionReason
		line       int
	}
	want := []wantMatch{
		// Line 1
		{"svc-42", TextProtectionNone, 1},
		{"api-51", TextProtectionNone, 1},
		{"api-7", TextProtectionFilePath, 1}, // api-7.sqlite inside inline code
		{"api-7", TextProtectionNone, 1},     // --pellet api-7 inside inline code
		// Line 2
		{"api-7", TextProtectionNone, 2},                     // link label
		{"api-7", TextProtectionMarkdownLinkDestination, 2},  // link destination
		{"svc-42", TextProtectionNone, 2},                    // link label
		{"svc-42", TextProtectionMarkdownLinkDestination, 2}, // link destination
		// Line 3
		{"api-7", TextProtectionNone, 3},                    // image alt
		{"api-7", TextProtectionMarkdownLinkDestination, 3}, // image destination
		{"api-51", TextProtectionNone, 3},                   // ref link label
		// Line 4
		{"api-51", TextProtectionMarkdownLinkDestination, 4}, // ref link def destination
		// Line 5
		{"api-7", TextProtectionURL, 5},
		{"svc-42", TextProtectionURL, 5},
		{"api-51", TextProtectionURL, 5},
		{"api-7", TextProtectionURL, 5},
		{"api-7", TextProtectionURL, 5},
		// Line 6
		{"api-7", TextProtectionFilePath, 6},
		{"svc-42", TextProtectionFilePath, 6},
		{"api-51", TextProtectionFilePath, 6},
		{"api-7", TextProtectionFilePath, 6},
		{"api-7", TextProtectionFilePath, 6},
		{"api-42", TextProtectionFilePath, 6},
		// Line 7 (all prose punctuation)
		{"api-7", TextProtectionNone, 7},
		{"svc-42", TextProtectionNone, 7},
		{"api-51", TextProtectionNone, 7},
		{"api-7", TextProtectionNone, 7},
		{"api-7", TextProtectionNone, 7},
		{"api-7", TextProtectionNone, 7},
		{"api-7", TextProtectionNone, 7},
		{"api-7", TextProtectionNone, 7},
		{"api-7", TextProtectionNone, 7},
		{"api-7", TextProtectionNone, 7},
		// Line 8: only api-70 matches (as #70, NOT api-7); all other tokens rejected
		{"api-70", TextProtectionNone, 8},
		// Line 10-12: fenced code block
		{"api-51", TextProtectionNone, 10},
		{"api-7", TextProtectionURL, 11},
		{"api-7", TextProtectionFilePath, 12},
	}

	if len(matches) != len(want) {
		for i, m := range matches {
			t.Logf("got[%d]: line=%d col=%d token=%q prot=%q snippet=%q", i, m.Line, m.Column, m.Token, m.Protection, m.Snippet)
		}
		t.Fatalf("got %d matches, want %d", len(matches), len(want))
	}
	for i, w := range want {
		got := matches[i]
		if got.Token != w.token || got.Protection != w.protection || got.Line != w.line {
			t.Errorf("match[%d] = (token=%q prot=%q line=%d), want (token=%q prot=%q line=%d) snippet=%q",
				i, got.Token, got.Protection, got.Line, w.token, w.protection, w.line, got.Snippet)
		}
		if got.Column <= 0 || got.Snippet == "" {
			t.Errorf("match[%d] missing location/snippet: %+v", i, got)
		}
	}
}

func TestRewritePelletReferencesOnceCyclicAndCRLF(t *testing.T) {
	t.Parallel()

	// Cyclic swap: api-1 -> api-2 and api-2 -> api-1, plus CRLF preservation.
	original := "First api-1 then api-2.\r\nBack to api-2 and api-1.\r\n"
	matches := ScanPelletReferencesForImport(original, []string{"api"})
	if len(matches) != 4 {
		t.Fatalf("got %d matches, want 4", len(matches))
	}
	replacements := map[int]string{
		0: "api-2",
		1: "api-1",
		2: "api-1",
		3: "api-2",
	}
	rewritten := RewritePelletReferencesOnce(original, matches, replacements)
	want := "First api-2 then api-1.\r\nBack to api-1 and api-2.\r\n"
	if rewritten != want {
		t.Fatalf("rewritten = %q, want %q", rewritten, want)
	}

	diff := UnifiedLineDiff(original, rewritten)
	if !strings.Contains(diff, "-First api-1 then api-2.\n+First api-2 then api-1.\n") ||
		!strings.Contains(diff, "-Back to api-2 and api-1.\n+Back to api-1 and api-2.\n") {
		t.Fatalf("unexpected diff:\n%s", diff)
	}
}

func TestComputeImportMatchIDDeterministic(t *testing.T) {
	t.Parallel()

	id1 := ComputeImportMatchID("deadbeef", "pellet:api-7", "description", 12)
	id2 := ComputeImportMatchID("deadbeef", "pellet:api-7", "description", 12)
	id3 := ComputeImportMatchID("deadbeef", "pellet:api-7", "description", 13)
	id4 := ComputeImportMatchID("cafebabe", "pellet:api-7", "description", 12)
	if id1 != id2 {
		t.Fatalf("non-deterministic match id: %q vs %q", id1, id2)
	}
	if !strings.HasPrefix(id1, "m_") || len(id1) != 18 {
		t.Fatalf("unexpected match id format: %q", id1)
	}
	if id1 == id3 || id1 == id4 {
		t.Fatalf("match ids collided: %q %q %q", id1, id3, id4)
	}
}

func TestScanPelletReferencesForImportEdgeCases(t *testing.T) {
	t.Parallel()

	// Inline code inside Markdown link label, angle-bracket destination, parenthesized URL,
	// Wikipedia balanced-paren URL, and longest-token redirect preference.
	text := "Run [`pl show api-v2-7`](<docs/my dir/api-7.md>) and (https://example.com/api-7) and https://en.wikipedia.org/wiki/Spec_(api-7)."
	matches := ScanPelletReferencesForImport(text, []string{"api", "api-v2"})
	if len(matches) != 4 {
		t.Fatalf("got %d matches (%+v), want 4", len(matches), matches)
	}
	if matches[0].Token != "api-v2-7" || matches[0].Reference.ProjectCode != "api-v2" || matches[0].Protection != TextProtectionNone {
		t.Fatalf("match[0] = %+v", matches[0])
	}
	if matches[1].Token != "api-7" || matches[1].Protection != TextProtectionMarkdownLinkDestination {
		t.Fatalf("match[1] = %+v", matches[1])
	}
	if matches[2].Token != "api-7" || matches[2].Protection != TextProtectionURL {
		t.Fatalf("match[2] = %+v", matches[2])
	}
	if matches[3].Token != "api-7" || matches[3].Protection != TextProtectionURL {
		t.Fatalf("match[3] = %+v", matches[3])
	}

	// Long-line snippet truncation keeps the token visible with ellipsis.
	longLine := strings.Repeat("a", 90) + " api-7 " + strings.Repeat("b", 90)
	longMatches := ScanPelletReferencesForImport(longLine, []string{"api"})
	if len(longMatches) != 1 {
		t.Fatalf("got %d matches, want 1", len(longMatches))
	}
	if !strings.Contains(longMatches[0].Snippet, "api-7") || !strings.HasPrefix(longMatches[0].Snippet, "...") || !strings.HasSuffix(longMatches[0].Snippet, "...") {
		t.Fatalf("unexpected truncated snippet: %q", longMatches[0].Snippet)
	}
}

func TestScanPelletReferencesURLApostrophesAndParenthesizedPaths(t *testing.T) {
	t.Parallel()

	text := strings.Join([]string{
		"Query URL https://example.com/?q='api-7' and \"https://example.com/?q='api-7'\" and (https://example.com/?q='api-7').",
		"Bracket URLs https://example.com/?filter[id]=api-7 and http://[::1]:8080?id=api-7.",
		"Single-quoted URL list ['https://example.com/api-1','api-7'] leaves second token prose.",
		"Paren paths: docs/(api-7).md, (docs/(api-7).md)., src/(api-7)/page.tsx, (api-7).md, app/[api-7]/page.tsx, C:\\work\\(api-7)\\file.go.",
		"Markdown link [api-7](docs/(api-7).md) rewrites label and protects destination; [docs/(api-7).md](https://example.com/x) protects path label.",
		"Prose parens: (api-7), ((api-7)), (api-7)., foo(api-7, docs/bar.md), obj.method(api-7).",
	}, "\n")

	matches := ScanPelletReferencesForImport(text, []string{"api"})
	type wantMatch struct {
		token      string
		protection TextProtectionReason
		line       int
	}
	want := []wantMatch{
		// Line 1: all three URLs preserve apostrophes and protect api-7
		{"api-7", TextProtectionURL, 1},
		{"api-7", TextProtectionURL, 1},
		{"api-7", TextProtectionURL, 1},
		// Line 2: balanced brackets inside URLs protect api-7
		{"api-7", TextProtectionURL, 2},
		{"api-7", TextProtectionURL, 2},
		// Line 3: single-quoted URL ends at closing quote, leaving api-7 rewritable
		{"api-1", TextProtectionURL, 3},
		{"api-7", TextProtectionNone, 3},
		// Line 4: complete file path spans containing parentheses/brackets
		{"api-7", TextProtectionFilePath, 4},
		{"api-7", TextProtectionFilePath, 4},
		{"api-7", TextProtectionFilePath, 4},
		{"api-7", TextProtectionFilePath, 4},
		{"api-7", TextProtectionFilePath, 4},
		{"api-7", TextProtectionFilePath, 4},
		// Line 5: Markdown link label vs destination
		{"api-7", TextProtectionNone, 5},
		{"api-7", TextProtectionMarkdownLinkDestination, 5},
		{"api-7", TextProtectionFilePath, 5},
		// Line 6: non-path parenthesized prose/calls remain rewritable
		{"api-7", TextProtectionNone, 6},
		{"api-7", TextProtectionNone, 6},
		{"api-7", TextProtectionNone, 6},
		{"api-7", TextProtectionNone, 6},
		{"api-7", TextProtectionNone, 6},
	}

	if len(matches) != len(want) {
		for i, m := range matches {
			t.Logf("got[%d]: line=%d col=%d token=%q prot=%q snippet=%q", i, m.Line, m.Column, m.Token, m.Protection, m.Snippet)
		}
		t.Fatalf("got %d matches, want %d", len(matches), len(want))
	}
	for i, w := range want {
		got := matches[i]
		if got.Token != w.token || got.Protection != w.protection || got.Line != w.line {
			t.Errorf("match[%d] = (token=%q prot=%q line=%d), want (token=%q prot=%q line=%d) snippet=%q",
				i, got.Token, got.Protection, got.Line, w.token, w.protection, w.line, got.Snippet)
		}
	}

	// Verify rewriting unprotected matches leaves https://example.com/?q='api-7' and docs/(api-7).md untouched.
	replacements := make(map[int]string)
	for i, m := range matches {
		if m.Protection == TextProtectionNone {
			replacements[i] = "core-90"
		}
	}
	rewritten := RewritePelletReferencesOnce(text, matches, replacements)
	for _, mustStay := range []string{
		"https://example.com/?q='api-7'",
		"docs/(api-7).md",
		"src/(api-7)/page.tsx",
		"(api-7).md",
	} {
		if !strings.Contains(rewritten, mustStay) {
			t.Fatalf("expected protected %q to stay unchanged in:\n%s", mustStay, rewritten)
		}
	}
	for _, mustRewrite := range []string{
		"['https://example.com/api-1','core-90']",
		"[core-90](docs/(api-7).md)",
		"(core-90), ((core-90)), (core-90)., foo(core-90, docs/bar.md), obj.method(core-90).",
	} {
		if !strings.Contains(rewritten, mustRewrite) {
			t.Fatalf("expected unprotected rewrite %q in:\n%s", mustRewrite, rewritten)
		}
	}
}

func TestScanPelletReferencesAdjacentMarkdownLinksAndExtendedFilenames(t *testing.T) {
	t.Parallel()

	text := strings.Join([]string{
		"[api-1](docs/x.md)[api-2](docs/y.md)",
		"[api-1](docs/api-1.md)[api-2](docs/api-2.md)",
		"[api-1](docs/(api-7).md)[api-2](docs/(api-8).md)",
		`[api-1](docs/x.md "see api-3")[api-2](docs/y.md) and [api-1](docs/x.md (docs/title.md))[api-2](docs/y.md)`,
		"![api-1](img/a.png)![api-2](img/b.png) and [api-1](docs/x.md)[api-2] and [docs/x.md]()[api-2](docs/y.md)",
		"[api-1](https://example.com/?q='api-7')[api-2](docs/(api-8).md)",
		"[api-1]:docs/api-2.md",
		"Files: api-7.code-workspace, api-7.mobileprovision, api-7.provisioningprofile, api-7.sqlite-wal, api-7.sqlite-journal.",
		"More files: api-7.c++, api-7.f#, api-7.backup_1, api-7.json~, api-7.7z, (api-7).code-workspace, api-7.code-workspace:12:4, (api-7.mobileprovision).",
		"Prose: api-7., api-7, api-7; api-7: api-7! api-7? (api-7). [api-7]. api-7... ...api-7 api-7..api-8 obj.method(api-7). arr.items[api-7] api-7.\u201d",
	}, "\n")

	matches := ScanPelletReferencesForImport(text, []string{"api"})
	type wantMatch struct {
		token      string
		protection TextProtectionReason
		line       int
	}
	want := []wantMatch{
		// Line 1: adjacent links isolate destinations from following labels
		{"api-1", TextProtectionNone, 1},
		{"api-2", TextProtectionNone, 1},
		// Line 2: adjacent links with IDs in both labels and destinations
		{"api-1", TextProtectionNone, 2},
		{"api-1", TextProtectionMarkdownLinkDestination, 2},
		{"api-2", TextProtectionNone, 2},
		{"api-2", TextProtectionMarkdownLinkDestination, 2},
		// Line 3: adjacent links with parenthesized paths in destinations
		{"api-1", TextProtectionNone, 3},
		{"api-7", TextProtectionMarkdownLinkDestination, 3},
		{"api-2", TextProtectionNone, 3},
		{"api-8", TextProtectionMarkdownLinkDestination, 3},
		// Line 4: adjacent links with quoted or parenthesized titles
		{"api-1", TextProtectionNone, 4},
		{"api-3", TextProtectionNone, 4},
		{"api-2", TextProtectionNone, 4},
		{"api-1", TextProtectionNone, 4},
		{"api-2", TextProtectionNone, 4},
		// Line 5: adjacent images, link followed by bracketed label, and empty destination link
		{"api-1", TextProtectionNone, 5},
		{"api-2", TextProtectionNone, 5},
		{"api-1", TextProtectionNone, 5},
		{"api-2", TextProtectionNone, 5},
		{"api-2", TextProtectionNone, 5},
		// Line 6: adjacent links combining URL apostrophe and parenthesized path destinations
		{"api-1", TextProtectionNone, 6},
		{"api-7", TextProtectionMarkdownLinkDestination, 6},
		{"api-2", TextProtectionNone, 6},
		{"api-8", TextProtectionMarkdownLinkDestination, 6},
		// Line 7: reference link definition without space after colon
		{"api-1", TextProtectionNone, 7},
		{"api-2", TextProtectionMarkdownLinkDestination, 7},
		// Line 8: long and hyphenated file extensions
		{"api-7", TextProtectionFilePath, 8},
		{"api-7", TextProtectionFilePath, 8},
		{"api-7", TextProtectionFilePath, 8},
		{"api-7", TextProtectionFilePath, 8},
		{"api-7", TextProtectionFilePath, 8},
		// Line 9: non-alphanumeric extensions, digit-prefixed ext, parens, line:col
		{"api-7", TextProtectionFilePath, 9},
		{"api-7", TextProtectionFilePath, 9},
		{"api-7", TextProtectionFilePath, 9},
		{"api-7", TextProtectionFilePath, 9},
		{"api-7", TextProtectionFilePath, 9},
		{"api-7", TextProtectionFilePath, 9},
		{"api-7", TextProtectionFilePath, 9},
		{"api-7", TextProtectionFilePath, 9},
		// Line 10: ordinary prose punctuation and member access remain rewritable
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-8", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
		{"api-7", TextProtectionNone, 10},
	}

	if len(matches) != len(want) {
		for i, m := range matches {
			t.Logf("got[%d]: line=%d col=%d token=%q prot=%q snippet=%q", i, m.Line, m.Column, m.Token, m.Protection, m.Snippet)
		}
		t.Fatalf("got %d matches, want %d", len(matches), len(want))
	}
	for i, w := range want {
		got := matches[i]
		if got.Token != w.token || got.Protection != w.protection || got.Line != w.line {
			t.Errorf("match[%d] = (token=%q prot=%q line=%d), want (token=%q prot=%q line=%d) snippet=%q",
				i, got.Token, got.Protection, got.Line, w.token, w.protection, w.line, got.Snippet)
		}
	}

	replacements := make(map[int]string)
	for i, m := range matches {
		if m.Protection == TextProtectionNone {
			replacements[i] = "core-" + strings.TrimPrefix(m.Token, "api-")
		}
	}
	rewritten := RewritePelletReferencesOnce(text, matches, replacements)
	for _, mustStay := range []string{
		"api-7.code-workspace",
		"api-7.mobileprovision",
		"api-7.provisioningprofile",
		"api-7.sqlite-wal",
		"api-7.c++",
		"api-7.f#",
		"api-7.backup_1",
		"api-7.json~",
		"api-7.7z",
		"(api-7).code-workspace",
		"docs/(api-7).md",
	} {
		if !strings.Contains(rewritten, mustStay) {
			t.Fatalf("expected protected %q to stay unchanged in:\n%s", mustStay, rewritten)
		}
	}
	for _, mustRewrite := range []string{
		"[core-1](docs/x.md)[core-2](docs/y.md)",
		"[core-1](docs/api-1.md)[core-2](docs/api-2.md)",
		"[core-1](docs/(api-7).md)[core-2](docs/(api-8).md)",
		"![core-1](img/a.png)![core-2](img/b.png)",
		"[core-1]:docs/api-2.md",
	} {
		if !strings.Contains(rewritten, mustRewrite) {
			t.Fatalf("expected unprotected rewrite %q in:\n%s", mustRewrite, rewritten)
		}
	}
}
