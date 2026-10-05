package grid_test

import (
	"strings"
	"testing"

	"github.com/gosom/google-maps-scraper/grid"
)

func TestReadPoints(t *testing.T) {
	points, err := grid.ReadPoints(strings.NewReader("# comment\n51.05,-114.07,15\n\n 51.06 , -114.08 , 16 \n"))
	if err != nil {
		t.Fatal(err)
	}

	want := []grid.Point{{Lat: 51.05, Lon: -114.07, Zoom: 15}, {Lat: 51.06, Lon: -114.08, Zoom: 16}}
	if len(points) != 2 || points[0] != want[0] || points[1] != want[1] {
		t.Fatalf("points = %+v", points)
	}

	for _, bad := range []string{"51.05,-114.07", "91,0,15", "1,2,0", "a,b,c"} {
		if _, err := grid.ReadPoints(strings.NewReader(bad)); err == nil {
			t.Errorf("want error for %q", bad)
		}
	}
}
