package main

import (
	"encoding/csv"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gosom/google-maps-scraper/grid"
)

// square is a 1x1 degree place with a hole in its south-west quarter.
func testArea() *placeArea {
	outer := [][2]float64{{0, 0}, {1, 0}, {1, 1}, {0, 1}, {0, 0}}
	hole := [][2]float64{{0, 0}, {0.5, 0}, {0.5, 0.5}, {0, 0.5}, {0, 0}}

	return &placeArea{
		name:     "Test",
		bbox:     grid.BoundingBox{MinLat: 0, MinLon: 0, MaxLat: 1, MaxLon: 1},
		polygons: [][][][2]float64{{outer, hole}},
	}
}

func TestPlaceAreaContains(t *testing.T) {
	a := testArea()

	for _, tc := range []struct {
		lat, lon float64
		want     bool
	}{
		{0.75, 0.75, true},
		{0.25, 0.25, false}, // in the hole
		{1.5, 0.5, false},   // outside the bbox
	} {
		if got := a.contains(tc.lat, tc.lon); got != tc.want {
			t.Errorf("contains(%v, %v) = %v, want %v", tc.lat, tc.lon, got, tc.want)
		}
	}
}

func TestPlanCellsKeepsBusyAreasBusiestFirst(t *testing.T) {
	a := testArea()

	var pois []latLon

	// Dense downtown: 100 businesses in one spot -> split into 4 zoomed-in squares.
	for i := 0; i < 100; i++ {
		pois = append(pois, latLon{0.80, 0.80})
	}

	// Small cluster elsewhere, a lone business (skipped), and businesses in the hole (outside).
	pois = append(pois, latLon{0.60, 0.95}, latLon{0.60, 0.95}, latLon{0.95, 0.55}, latLon{0.25, 0.25}, latLon{0.25, 0.25})

	plan := planCells(a, pois, []settlement{{latLon{0.55, 0.70}, settlementWeights["village"]}}, 100)

	if plan.busyCells != 3 || plan.usedCells != 3 {
		t.Fatalf("busy=%d used=%d, want 3/3 (downtown, cluster, village)", plan.busyCells, plan.usedCells)
	}

	if len(plan.points) != 6 || plan.points[0].Zoom != denseZoom || plan.points[4].Zoom != deepZoom {
		t.Fatalf("points = %+v, want 4 dense points first then 2 regular", plan.points)
	}

	if plan.poisTotal != 103 || plan.poisCovered != 102 {
		t.Fatalf("pois total=%d covered=%d, want 103/102", plan.poisTotal, plan.poisCovered)
	}

	limited := planCells(a, pois, nil, 1)
	if limited.usedCells != 1 || len(limited.points) != 1 {
		t.Fatalf("limit 1: used=%d points=%d", limited.usedCells, len(limited.points))
	}
}

func TestEvenGridPlanStaysInsideBoundary(t *testing.T) {
	plan := evenGridPlan(testArea(), 100)

	if !plan.fallback || len(plan.points) == 0 {
		t.Fatalf("plan = %+v", plan)
	}

	for _, p := range plan.points {
		if p.Lat < 0.5 && p.Lon < 0.5 {
			t.Fatalf("point %+v lies in the hole", p)
		}
	}
}

func TestParseActivity(t *testing.T) {
	data := `{"elements":[
		{"type":"node","lat":1,"lon":2},
		{"type":"way","center":{"lat":3,"lon":4}},
		{"type":"node","lat":5,"lon":6,"tags":{"place":"town","name":"X"}},
		{"type":"node","lat":7,"lon":8,"tags":{"place":"farm"}}
	]}`

	pois, settlements, err := parseActivity([]byte(data))
	if err != nil {
		t.Fatal(err)
	}

	if len(pois) != 3 || pois[1] != (latLon{3, 4}) || len(settlements) != 1 || settlements[0].weight != settlementWeights["town"] {
		t.Fatalf("pois=%v settlements=%v", pois, settlements)
	}

	if _, _, err := parseActivity([]byte(`{"remark":"runtime error: Query timed out","elements":[]}`)); err == nil {
		t.Fatal("want error for an Overpass timeout remark")
	}
}

func TestMergeAreaResultsDropsOutsideAndDuplicates(t *testing.T) {
	dir := t.TempDir()
	header := []string{"title", "place_id", "latitude", "longitude"}

	p1 := filepath.Join(dir, "raw-place1.csv")
	writeCSV(t, p1, [][]string{header, {"in", "1", "0.75", "0.75"}, {"hole", "2", "0.25", "0.25"}, {"dup", "1", "0.75", "0.75"}})

	p2 := filepath.Join(dir, "raw-place2.csv")
	writeCSV(t, p2, [][]string{header, {"also in", "3", "0.9", "0.9"}, {"dup across places", "1", "0.75", "0.75"}})

	out := filepath.Join(dir, "results.csv")

	outside, err := mergeAreaResults([]string{p1, p2}, []*placeArea{testArea(), testArea()}, out)
	if err != nil {
		t.Fatal(err)
	}

	got := readCSVTitles(t, out)
	if outside != 1 || strings.Join(got, ",") != "in,also in" {
		t.Fatalf("outside=%d titles=%v", outside, got)
	}
}

func readCSVTitles(t *testing.T, path string) []string {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}

	titles := make([]string, 0, len(rows))
	for _, r := range rows[1:] {
		titles = append(titles, r[0])
	}

	return titles
}

func TestOverpassQueryAndTiles(t *testing.T) {
	q := overpassQuery(grid.BoundingBox{MinLat: 50.8, MinLon: -114.3, MaxLat: 51.2, MaxLon: -113.9})
	if !strings.Contains(q, `nwr["shop"](50.800000,-114.300000,51.200000,-113.900000)`) {
		t.Fatalf("query = %s", q)
	}

	if got := len(activityTiles(testArea())); got != 1 {
		t.Fatalf("small place tiles = %d, want 1", got)
	}

	// A 3x3 degree place shaped like an L: the top-right tile is empty and skipped.
	l := &placeArea{
		bbox:     grid.BoundingBox{MinLat: 0, MinLon: 0, MaxLat: 3, MaxLon: 3},
		polygons: [][][][2]float64{{{{0, 0}, {3, 0}, {3, 1}, {1, 1}, {1, 3}, {0, 3}, {0, 0}}}},
	}

	if got := len(activityTiles(l)); got != 5 {
		t.Fatalf("L-shaped place tiles = %d, want 5 of 9", got)
	}
}
