package main

import (
	"archive/zip"
	"context"
	"encoding/csv"
	"io"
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

func TestFilterLeadsWritesFormattedWorkbook(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.csv")
	out := filepath.Join(dir, "leads.xlsx")

	rows := [][]string{
		{"input_id", "title", "link", "website", "phone", "review_count", "review_rating", "owner", "complete_address", "user_reviews"},
		{"1", "Own Site Co", "https://maps.google.com/?cid=1", "https://ownsite.example", "111", "50", "4.6",
			`{"id":"","name":"Own Site Co (Owner)","link":""}`, `{"street":"1 Main St","city":"Jaipur","postal_code":"302001","state":"Rajasthan","country":"IN"}`, "[long reviews]"},
		{"2", "No Site Co", "https://maps.google.com/?cid=2", "", "222", "3", "4.0", "", "", ""},
		{"3", "Insta Co", "https://maps.google.com/?cid=3", "https://instagram.com/a", "", "10", "", "", "", ""},
	}

	f, err := os.Create(in)
	if err != nil {
		t.Fatal(err)
	}

	if err := csv.NewWriter(f).WriteAll(rows); err != nil {
		t.Fatal(err)
	}

	f.Close()

	crit := filterCriteria{ops: []filterOp{{kind: "max_reviews", connector: "and", intVal: 100}}}

	total, kept, err := filterLeads(context.Background(), in, out, crit)
	if err != nil {
		t.Fatal(err)
	}

	if total != 3 || kept != 3 {
		t.Fatalf("total=%d kept=%d, want 3/3", total, kept)
	}

	zr, err := zip.OpenReader(out)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()

	files := map[string]string{}

	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}

		data, _ := io.ReadAll(rc)
		rc.Close()
		files[zf.Name] = string(data)
	}

	sheet := files["xl/worksheets/sheet1.xml"]

	for _, want := range []string{">Business name<", ">Phone<", ">Google Maps<", ">Lead status<", ">Notes<", ">https://maps.google.com/?cid=1<", ">Jaipur<", ">302001<", "<hyperlinks>"} {
		if !strings.Contains(sheet, want) {
			t.Errorf("sheet missing %q", want)
		}
	}

	for _, unwanted := range []string{"input_id", "user_reviews", "long reviews", "(Owner)"} {
		if strings.Contains(sheet, unwanted) {
			t.Errorf("sheet should not contain %q", unwanted)
		}
	}

	noSite, insta, own := strings.Index(sheet, ">No Site Co<"), strings.Index(sheet, ">Insta Co<"), strings.Index(sheet, ">Own Site Co<")
	if !(noSite < insta && insta < own) {
		t.Errorf("want order no website, generic link, own site; got indexes %d %d %d", noSite, insta, own)
	}

	if !strings.Contains(files["xl/worksheets/_rels/sheet1.xml.rels"], `Target="https://maps.google.com/?cid=1" TargetMode="External"`) {
		t.Error("Maps hyperlink relationship missing")
	}
}

func TestFilterLeadsEmptyResults(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.csv")

	if err := os.WriteFile(in, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	total, kept, err := filterLeads(context.Background(), in, filepath.Join(dir, "leads.xlsx"), filterCriteria{})
	if err != nil || total != 0 || kept != 0 {
		t.Fatalf("got total=%d kept=%d err=%v, want 0/0/nil", total, kept, err)
	}
}
