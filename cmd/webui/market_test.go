package main

import (
	"encoding/csv"
	"os"
	"path/filepath"
	"testing"

	"github.com/gosom/google-maps-scraper/grid"
)

func writeCSV(t *testing.T, path string, rows [][]string) {
	t.Helper()

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := csv.NewWriter(f).WriteAll(rows); err != nil {
		t.Fatal(err)
	}
}

func TestMergeAndComputeMarket(t *testing.T) {
	dir := t.TempDir()
	header := []string{"input_id", "title", "website", "place_id", "latitude", "longitude"}

	// Place 0 (grid run): ids carry a uuid suffix; "far" lies outside the area.
	place0 := filepath.Join(dir, "raw-place1.csv")
	writeCSV(t, place0, [][]string{
		header,
		{"s0p0t0-uuid1", "a", "", "1", "40.0", "-105.1"},
		{"s0p0t0-uuid1", "b", "https://instagram.com/b", "2", "40.0", "-105.1"},
		{"s1p0t0-uuid2", "c", "https://c-salon.com", "3", "40.0", "-105.1"},
		{"s1p0t0-uuid2", "dup", "", "1", "40.0", "-105.1"},
		{"s0p0t1-uuid3", "far", "", "9", "39.6", "-104.9"},
	})

	// Place 1: area lookup failed for it, so no area filtering applies.
	place1 := filepath.Join(dir, "raw-place2.csv")
	writeCSV(t, place1, [][]string{
		header,
		{"s0p1t0-uuid4", "d", "", "4", "10.0", "10.0"},
	})

	areas := []*grid.BoundingBox{{MinLat: 39.9, MinLon: -105.2, MaxLat: 40.1, MaxLon: -105.0}, nil}

	out, err := mergeResults([]string{place0, place1}, areas, filepath.Join(dir, "results.csv"))
	if err != nil {
		t.Fatal(err)
	}

	if len(out.rows) != 4 || out.outside != 1 {
		t.Fatalf("rows=%d outside=%d, want 4 rows and 1 outside", len(out.rows), out.outside)
	}

	spec := searchSpec{
		services: []serviceSpec{{Label: "Salon"}, {Label: "Spa"}},
		places:   []string{"Boulder", "Elsewhere"},
		coverage: coverageThorough,
	}

	m := computeMarket(out, spec)

	o := m.Overall
	if o.Total != 4 || o.NoWebsite != 2 || o.GenericOnly != 1 || o.OwnWebsite != 1 || o.NoRealWebsite != 3 {
		t.Fatalf("overall = %+v", o)
	}

	if o.NoWebsitePct != 50 || o.NoRealWebsitePct != 75 {
		t.Fatalf("pcts = %v / %v, want 50 / 75", o.NoWebsitePct, o.NoRealWebsitePct)
	}

	if len(m.Groups) != 4 {
		t.Fatalf("groups = %d, want 4 (2 services x 2 places)", len(m.Groups))
	}

	// Groups are service-major: Salon@Boulder, Salon@Elsewhere, Spa@Boulder, Spa@Elsewhere.
	want := []int{2, 1, 1, 0}
	for i, g := range m.Groups {
		if g.Total != want[i] {
			t.Errorf("group %s @ %s total = %d, want %d", g.Service, g.Place, g.Total, want[i])
		}
	}
}

func TestMergeResultsEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "raw.csv")

	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := mergeResults([]string{path}, nil, filepath.Join(dir, "results.csv"))
	if err != nil || len(out.rows) != 0 {
		t.Fatalf("got %+v, %v", out, err)
	}

	if m := computeMarket(out, searchSpec{}); m.Overall.Total != 0 {
		t.Fatalf("total = %d, want 0", m.Overall.Total)
	}
}

func TestGridSettingsCapsCells(t *testing.T) {
	// Roughly 55 x 45 km, a large metro area.
	bbox := grid.BoundingBox{MinLat: 30.0, MinLon: -98.0, MaxLat: 30.5, MaxLon: -97.5}

	cellKm, zoom := gridSettings(bbox)
	if n := grid.EstimateCellCount(bbox, cellKm); n > maxGridCells {
		t.Fatalf("cells = %d at %.1f km, want <= %d", n, cellKm, maxGridCells)
	}

	if zoom < 13 || zoom > 15 {
		t.Fatalf("zoom = %d", zoom)
	}

	small := grid.BoundingBox{MinLat: 30.0, MinLon: -98.0, MaxLat: 30.05, MaxLon: -97.95}
	if km, z := gridSettings(small); km != 1 || z != 15 {
		t.Fatalf("small area got %.1f km zoom %d, want 1 km zoom 15", km, z)
	}
}

func TestCleanAnalyzeText(t *testing.T) {
	if got := cleanAnalyzeText("  dental\nclinic \r\n extra "); got != "dental clinic extra" {
		t.Fatalf("got %q", got)
	}
}
