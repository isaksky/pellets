package domain

import (
	"reflect"
	"testing"
)

func TestScanPelletReferences(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		codes []string
		want  []PelletReferenceMatch
	}{
		{
			name:  "basic prose code spans and aliases",
			text:  "After svc-42, run `pl show api-51`. See (api-8) and api-7!",
			codes: []string{"api", "svc"},
			want: []PelletReferenceMatch{
				{Start: 6, End: 12, Token: "svc-42", Reference: PelletReference{ProjectCode: "svc", Number: 42}},
				{Start: 27, End: 33, Token: "api-51", Reference: PelletReference{ProjectCode: "api", Number: 51}},
				{Start: 41, End: 46, Token: "api-8", Reference: PelletReference{ProjectCode: "api", Number: 8}},
				{Start: 52, End: 57, Token: "api-7", Reference: PelletReference{ProjectCode: "api", Number: 7}},
			},
		},
		{
			name:  "rejects adjacent letters digits underscores and hyphens",
			text:  "api-70 other-api-7 api-7-test foo_api-7 xapi-7 api-7x api-7_y API-7 api-07 api-0 api-999999999999999999999",
			codes: []string{"api"},
			want: []PelletReferenceMatch{
				{Start: 0, End: 6, Token: "api-70", Reference: PelletReference{ProjectCode: "api", Number: 70}},
			},
		},
		{
			name:  "longest code wins for overlapping prefixes",
			text:  "Check api-v2-12 and api-2-9 and api-3.",
			codes: []string{"api", "api-v2", "api-2"},
			want: []PelletReferenceMatch{
				{Start: 6, End: 15, Token: "api-v2-12", Reference: PelletReference{ProjectCode: "api-v2", Number: 12}},
				{Start: 20, End: 27, Token: "api-2-9", Reference: PelletReference{ProjectCode: "api-2", Number: 9}},
				{Start: 32, End: 37, Token: "api-3", Reference: PelletReference{ProjectCode: "api", Number: 3}},
			},
		},
		{
			name:  "unicode boundaries and multiline fenced code",
			text:  "日本語 api-4、\n```sh\npl show svc-9\n```\nαapi-5 api-6β",
			codes: []string{"api", "svc"},
			want: []PelletReferenceMatch{
				{Start: 10, End: 15, Token: "api-4", Reference: PelletReference{ProjectCode: "api", Number: 4}},
				{Start: 33, End: 38, Token: "svc-9", Reference: PelletReference{ProjectCode: "svc", Number: 9}},
			},
		},
		{
			name:  "ignores invalid and duplicate codes",
			text:  "api-1",
			codes: []string{"", "INVALID", "api", "api"},
			want: []PelletReferenceMatch{
				{Start: 0, End: 5, Token: "api-1", Reference: PelletReference{ProjectCode: "api", Number: 1}},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ScanPelletReferences(test.text, test.codes)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("ScanPelletReferences(%q) =\n%#v\nwant:\n%#v", test.text, got, test.want)
			}
			for _, match := range got {
				if test.text[match.Start:match.End] != match.Token {
					t.Fatalf("byte offsets [%d:%d] = %q, want %q", match.Start, match.End, test.text[match.Start:match.End], match.Token)
				}
			}
		})
	}
}
