package main

import (
	"archive/zip"
	"encoding/xml"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteXLSXIsWellFormed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.xlsx")

	err := writeXLSX(path, []xlsxSheet{
		{name: "Leads", dataTable: true, rows: [][]any{
			{"title", "review_count"},
			{"Joe's <Cafe> & Bar\x01", 12.0},
			{"", 3},
		}},
		{name: "Summary", rows: [][]any{{xlsxBold("Search")}, {"Places", "Calgary; Pune"}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()

	want := map[string]bool{
		"[Content_Types].xml": false, "_rels/.rels": false, "xl/workbook.xml": false,
		"xl/_rels/workbook.xml.rels": false, "xl/styles.xml": false,
		"xl/worksheets/sheet1.xml": false, "xl/worksheets/sheet2.xml": false,
	}

	var sheet1 string

	for _, f := range zr.File {
		if _, ok := want[f.Name]; !ok {
			t.Errorf("unexpected file %s", f.Name)
			continue
		}

		want[f.Name] = true

		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}

		data, _ := io.ReadAll(rc)
		rc.Close()

		// Every part must be well-formed XML or Excel refuses the file.
		dec := xml.NewDecoder(strings.NewReader(string(data)))
		for {
			if _, err := dec.Token(); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s is not well-formed XML: %v", f.Name, err)
			}
		}

		if f.Name == "xl/worksheets/sheet1.xml" {
			sheet1 = string(data)
		}
	}

	for name, seen := range want {
		if !seen {
			t.Errorf("missing %s", name)
		}
	}

	for _, s := range []string{`<autoFilter ref="A1:B3"/>`, `state="frozen"`, `<v>12</v>`, `Joe&#39;s &lt;Cafe&gt; &amp; Bar<`} {
		if !strings.Contains(sheet1, s) {
			t.Errorf("sheet1 missing %q", s)
		}
	}
}

func TestColName(t *testing.T) {
	for i, want := range map[int]string{0: "A", 25: "Z", 26: "AA", 27: "AB", 701: "ZZ", 702: "AAA"} {
		if got := colName(i); got != want {
			t.Errorf("colName(%d) = %s, want %s", i, got, want)
		}
	}
}

func TestDescribeFilters(t *testing.T) {
	crit := filterCriteria{ops: []filterOp{
		{kind: "has_phone", connector: "and"},
		{kind: "no_website", connector: "or"},
		{kind: "max_website_score", connector: "or", intVal: 50},
	}}

	want := "Must: Has a phone number; Any of: No website, Poor website: score at most 50"
	if got := describeFilters(crit); got != want {
		t.Fatalf("got %q", got)
	}

	if got := describeFilters(filterCriteria{}); !strings.HasPrefix(got, "None") {
		t.Fatalf("got %q", got)
	}
}

func TestSummaryRowsIncludeSearchAndStats(t *testing.T) {
	rep := jobReport{
		spec: searchSpec{
			services: []serviceSpec{{Label: "Hotel / resort", Terms: []string{"hotel", "resort"}}},
			places:   []string{"Calgary, Alberta, Canada"},
			coverage: coverageThorough,
		},
		stats:   marketStats{Coverage: coverageThorough, Overall: websiteCounts{Total: 10, NoWebsite: 3, NoWebsitePct: 30}},
		kept:    3,
		started: time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC),
	}

	var flat []string

	for _, row := range summaryRows(rep) {
		for _, c := range row {
			switch v := c.(type) {
			case string:
				flat = append(flat, v)
			case xlsxBold:
				flat = append(flat, string(v))
			}
		}
	}

	joined := strings.Join(flat, "|")

	for _, s := range []string{"Hotel / resort (searches: hotel, resort)", "Calgary, Alberta, Canada", "Whole city", "No website at all", "2026-09-30 10:00"} {
		if !strings.Contains(joined, s) {
			t.Errorf("summary missing %q", s)
		}
	}
}

func TestProgressWriterParsesScraperLog(t *testing.T) {
	j := &job{Progress: &progress{SearchesTotal: 2}}
	w := &progressWriter{j: j}

	log := `{"level":"info","message":"starting scrapemate"}
{"message":"5 places found"}
{"job":"Job{URL: https://www.google.com/maps/search/plumber/@1,2,15z}","status":"success","message":"job finished"}
{"job":"Job{URL: https://www.google.com/maps/place/Joe/data=x}","message":"job finished"}
not json at all
{"job":"Job{URL: https://www.google.com/maps/search/plumber/@3,4,15z}","message":"job fin`

	// Split mid-line to check buffering across writes.
	_, _ = w.Write([]byte(log[:40]))
	_, _ = w.Write([]byte(log[40:]))
	_, _ = w.Write([]byte("ished\"}\n"))

	p := j.Progress
	if p.SearchesDone != 2 || p.DetailsDone != 1 || p.Found != 5 {
		t.Fatalf("progress = %+v", *p)
	}
}
