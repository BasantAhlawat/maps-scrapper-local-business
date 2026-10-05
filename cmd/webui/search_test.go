package main

import (
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestParseSearchSpec(t *testing.T) {
	form := url.Values{
		"services_json": {`[{"label":"Hotel / resort","terms":["hotel","resort"]},{"label":"hotel / RESORT"},{"label":"Plumber"}]`},
		"places_json":   {`["Calgary, Alberta, Canada","calgary, alberta, canada","Mumbai, Maharashtra, India"]`},
		"inactivity":    {"bogus"},
	}
	req := httptest.NewRequest("POST", "/api/run", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	spec, sp, err := parseSearchSpec(req)
	if err != nil {
		t.Fatal(err)
	}

	wantServices := []serviceSpec{
		{Label: "Hotel / resort", Terms: []string{"hotel", "resort"}},
		{Label: "Plumber", Terms: []string{"Plumber"}},
	}

	if !reflect.DeepEqual(spec.services, wantServices) {
		t.Fatalf("services = %+v", spec.services)
	}

	if !reflect.DeepEqual(spec.places, []string{"Calgary, Alberta, Canada", "Mumbai, Maharashtra, India"}) {
		t.Fatalf("places = %v", spec.places)
	}

	if spec.coverage != coverageThorough || sp.depth != 3 || sp.concurrency != 2 || sp.inactivity != "3m" {
		t.Fatalf("defaults: coverage=%s sp=%+v", spec.coverage, sp)
	}
}

func TestParseSearchSpecPlainFieldsAndMissing(t *testing.T) {
	req := httptest.NewRequest("POST", "/api/run", strings.NewReader("service=dog+groomer&city=Calgary&coverage=standard"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	spec, sp, err := parseSearchSpec(req)
	if err != nil {
		t.Fatal(err)
	}

	if len(spec.services) != 1 || spec.services[0].Terms[0] != "dog groomer" || spec.places[0] != "Calgary" || spec.coverage != coverageStandard {
		t.Fatalf("spec = %+v", spec)
	}
	if sp.depth != 1 || sp.concurrency != 2 {
		t.Fatalf("quick defaults: depth=%d concurrency=%d", sp.depth, sp.concurrency)
	}

	missing := httptest.NewRequest("POST", "/api/run", strings.NewReader("city=Calgary"))
	missing.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if _, _, err := parseSearchSpec(missing); err == nil {
		t.Fatal("want error when no service is picked")
	}
}

func TestQueryLinesAndIDs(t *testing.T) {
	spec := searchSpec{
		services: []serviceSpec{{Label: "Hotel / resort", Terms: []string{"hotel", "resort"}}, {Label: "Plumber", Terms: []string{"plumber"}}},
		places:   []string{"Calgary, Alberta, Canada", "Pune, Maharashtra, India"},
	}

	got := queryLines(spec, 1, true)
	want := []string{
		"hotel in Pune, Maharashtra, India #!# s0p1t0",
		"resort in Pune, Maharashtra, India #!# s0p1t1",
		"plumber in Pune, Maharashtra, India #!# s1p1t0",
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("queryLines = %q", got)
	}

	if got := queryLines(spec, 0, false)[0]; got != "hotel #!# s0p0t0" {
		t.Fatalf("grid query = %q", got)
	}

	cases := map[string][2]int{
		"s0p1t0":           {0, 1},
		"s12p3t1-abc-uuid": {12, 3},
		"":                 {-1, -1},
		"something-else":   {-1, -1},
	}

	for id, want := range cases {
		if s, p := parseQueryID(id); s != want[0] || p != want[1] {
			t.Errorf("parseQueryID(%q) = %d,%d want %v", id, s, p, want)
		}
	}
}

func TestCleanSearchTextStripsIDDelimiter(t *testing.T) {
	if got := cleanSearchText("dentist #!# s9p9\nin town"); got != "dentist s9p9 in town" {
		t.Fatalf("got %q", got)
	}
}
