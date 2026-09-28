package main

import (
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenericSiteDomain(t *testing.T) {
	cases := map[string]string{
		"https://www.instagram.com/some.cafe/": "instagram.com",
		"facebook.com/joes":                    "facebook.com",
		"http://joescafe.blogspot.com":         "blogspot.com",
		"https://joes.wixsite.com/home":        "wixsite.com",
		"https://linktr.ee/joes":               "linktr.ee",
		"https://www.yelp.com/biz/joes":        "yelp.com",
		"https://sites.google.com/view/joes":   "sites.google.com",
		"https://www.joescafe.com":             "",
		"https://box.com":                      "",
		"https://fedex.com":                    "",
	}

	for in, want := range cases {
		if got := genericSiteDomain(in); got != want {
			t.Errorf("genericSiteDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFilterCSVGenericScoredAndSorted(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.csv")
	out := filepath.Join(dir, "out.csv")

	rows := [][]string{
		{"title", "website", "phone", "review_count", "review_rating"},
		{"insta", "https://instagram.com/a", "1", "50", "4.6"},
		{"none", "", "2", "3", "4.0"},
		{"blog", "https://a.blogspot.com", "3", "10", "4.0"},
	}

	f, err := os.Create(in)
	if err != nil {
		t.Fatal(err)
	}

	if err := csv.NewWriter(f).WriteAll(rows); err != nil {
		t.Fatal(err)
	}

	f.Close()

	crit := filterCriteria{
		auditWebsites: true,
		ops: []filterOp{
			{kind: "no_website", connector: "or"},
			{kind: "max_website_score", connector: "or", intVal: 47},
		},
	}

	total, kept, err := filterCSV(context.Background(), in, out, crit)
	if err != nil {
		t.Fatal(err)
	}

	if total != 3 || kept != 3 {
		t.Fatalf("total=%d kept=%d, want 3/3", total, kept)
	}

	f, err = os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	got, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}

	wantHeader := []string{
		"Outcome", "Google Map Link", "title", "category", "address", "website", "phone", "plus_code",
		"review_count", "review_rating", "timezone", "website_score", "technical_score", "seo_score",
		"content_score", "trust_score", "conversion_score", "opportunity_score", "audit_notes",
	}

	if strings.Join(got[0], ",") != strings.Join(wantHeader, ",") {
		t.Fatalf("header = %v, want %v", got[0], wantHeader)
	}

	const titleCol, scoreCol = 2, 11

	if got[1][titleCol] != "none" || got[1][scoreCol] != "" {
		t.Errorf("first row = %v, want no-website row with blank score", got[1])
	}

	for _, r := range got[2:] {
		if r[0] != "" {
			t.Errorf("row %q Outcome = %q, want blank", r[titleCol], r[0])
		}

		if r[scoreCol] != "0" {
			t.Errorf("generic row %q score = %q, want 0", r[titleCol], r[scoreCol])
		}
	}
}
