package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gosom/google-maps-scraper/grid"
)

// Deep map analysis: instead of covering a place's whole bounding box with an
// even grid, find where businesses actually are (OpenStreetMap shops, offices,
// amenities and settlements inside the place's real boundary) and search only
// those squares, busiest first. Forests, lakes, farmland and land outside the
// boundary have no mapped activity and are skipped.

const (
	deepCellKm    = 2.0 // base square, searched at zoom 15
	deepZoom      = 15
	denseZoom     = 16 // dense squares are split into four 1 km squares
	denseMinPOIs  = 80
	busyMinPOIs   = 2
	settlementMin = 5 // settlement weight that keeps a square with few mapped businesses

	defaultMaxAreas = 300
	maxMaxAreas     = 3000

	activityTileDeg = 1.0 // map data is downloaded in tiles of at most this size
	mapCacheTTL     = 30 * 24 * time.Hour
)

var settlementWeights = map[string]int{
	"city": 50, "town": 20, "suburb": 10, "quarter": 8, "neighbourhood": 5, "village": 5, "hamlet": 1,
}

// overpassURLs are public OpenStreetMap query servers, tried in order.
var overpassURLs = []string{
	"https://overpass-api.de/api/interpreter",
	"https://overpass.kumi.systems/api/interpreter",
}

// placeArea is a geocoded place: its bounding box and, when known, its real
// boundary as polygons of rings of [lon, lat] points.
type placeArea struct {
	name     string
	bbox     grid.BoundingBox
	polygons [][][][2]float64
}

// contains reports whether lat/lon lies inside the place's boundary (or its
// bounding box when no boundary is known).
func (a *placeArea) contains(lat, lon float64) bool {
	b := a.bbox
	if lat < b.MinLat || lat > b.MaxLat || lon < b.MinLon || lon > b.MaxLon {
		return false
	}

	if len(a.polygons) == 0 {
		return true
	}

	for _, poly := range a.polygons {
		inside := false

		// Even-odd rule across outer ring and holes.
		for _, ring := range poly {
			for i, j := 0, len(ring)-1; i < len(ring); j, i = i, i+1 {
				xi, yi := ring[i][0], ring[i][1]
				xj, yj := ring[j][0], ring[j][1]

				if (yi > lat) != (yj > lat) && lon < (xj-xi)*(lat-yi)/(yj-yi)+xi {
					inside = !inside
				}
			}
		}

		if inside {
			return true
		}
	}

	return false
}

// locatePlace looks up a place's bounding box and boundary via Nominatim.
func locatePlace(ctx context.Context, place string) (*placeArea, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	q := url.Values{
		"q": {place}, "format": {"jsonv2"}, "limit": {"1"},
		"polygon_geojson": {"1"}, "polygon_threshold": {"0.005"},
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, nominatimURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("User-Agent", nominatimUserAgent)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("geocoding service returned HTTP %d", resp.StatusCode)
	}

	var results []struct {
		BoundingBox []string `json:"boundingbox"` // minLat, maxLat, minLon, maxLon
		GeoJSON     struct {
			Type        string          `json:"type"`
			Coordinates json.RawMessage `json:"coordinates"`
		} `json:"geojson"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&results); err != nil {
		return nil, fmt.Errorf("decoding geocoding response: %w", err)
	}

	if len(results) == 0 || len(results[0].BoundingBox) != 4 {
		return nil, errors.New("no matching place found")
	}

	r := results[0]
	b := r.BoundingBox

	bbox, err := grid.ParseBoundingBox(strings.Join([]string{b[0], b[2], b[1], b[3]}, ","))
	if err != nil {
		return nil, err
	}

	area := &placeArea{name: place, bbox: bbox}

	switch r.GeoJSON.Type {
	case "Polygon":
		var poly [][][2]float64
		if json.Unmarshal(r.GeoJSON.Coordinates, &poly) == nil {
			area.polygons = [][][][2]float64{poly}
		}
	case "MultiPolygon":
		_ = json.Unmarshal(r.GeoJSON.Coordinates, &area.polygons)
	}

	return area, nil
}

type latLon struct{ lat, lon float64 }

type settlement struct {
	latLon
	weight int
}

// fetchActivity downloads the locations of business-like OpenStreetMap
// features and settlements inside the place. Large places are read in tiles
// (only those touching the boundary); progress reports tiles done of total.
func fetchActivity(ctx context.Context, a *placeArea, progress func(done, total int)) ([]latLon, []settlement, error) {
	tiles := activityTiles(a)

	var (
		pois        []latLon
		settlements []settlement
	)

	for i, tile := range tiles {
		if progress != nil {
			progress(i, len(tiles))
		}

		p, s, err := fetchTile(ctx, tile)
		if err != nil {
			return nil, nil, err
		}

		pois = append(pois, p...)
		settlements = append(settlements, s...)
	}

	return pois, settlements, nil
}

// activityTiles splits the bounding box into tiles of at most activityTileDeg
// degrees and drops those that don't touch the place.
func activityTiles(a *placeArea) []grid.BoundingBox {
	b := a.bbox
	rows := int(math.Ceil((b.MaxLat - b.MinLat) / activityTileDeg))
	cols := int(math.Ceil((b.MaxLon - b.MinLon) / activityTileDeg))
	latStep := (b.MaxLat - b.MinLat) / float64(rows)
	lonStep := (b.MaxLon - b.MinLon) / float64(cols)

	var tiles []grid.BoundingBox

	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			t := grid.BoundingBox{
				MinLat: b.MinLat + float64(r)*latStep, MaxLat: b.MinLat + float64(r+1)*latStep,
				MinLon: b.MinLon + float64(c)*lonStep, MaxLon: b.MinLon + float64(c+1)*lonStep,
			}

			if rows*cols == 1 || a.touches(t) {
				tiles = append(tiles, t)
			}
		}
	}

	return tiles
}

// touches reports whether the place overlaps tile, checked by sampling points
// in the tile and boundary vertices inside it.
func (a *placeArea) touches(t grid.BoundingBox) bool {
	const samples = 6

	for i := 0; i < samples; i++ {
		for j := 0; j < samples; j++ {
			lat := t.MinLat + (t.MaxLat-t.MinLat)*(float64(i)+0.5)/samples
			lon := t.MinLon + (t.MaxLon-t.MinLon)*(float64(j)+0.5)/samples

			if a.contains(lat, lon) {
				return true
			}
		}
	}

	for _, poly := range a.polygons {
		for _, ring := range poly {
			for _, v := range ring {
				if v[1] > t.MinLat && v[1] < t.MaxLat && v[0] > t.MinLon && v[0] < t.MaxLon {
					return true
				}
			}
		}
	}

	return false
}

// fetchTile returns a tile's activity from the disk cache, or downloads it,
// trying each Overpass server and retrying once when they are busy.
func fetchTile(ctx context.Context, tile grid.BoundingBox) ([]latLon, []settlement, error) {
	cachePath := filepath.Join(dataDir, "mapcache", fmt.Sprintf("%.4f_%.4f_%.4f_%.4f.json", tile.MinLat, tile.MinLon, tile.MaxLat, tile.MaxLon))

	if info, err := os.Stat(cachePath); err == nil && time.Since(info.ModTime()) < mapCacheTTL {
		if data, err := os.ReadFile(cachePath); err == nil {
			if pois, settlements, err := parseActivity(data); err == nil {
				return pois, settlements, nil
			}
		}
	}

	var errs []error

	for attempt := 0; attempt < 2; attempt++ {
		for _, endpoint := range overpassURLs {
			data, err := downloadActivity(ctx, endpoint, tile)
			if err == nil {
				var pois []latLon

				var settlements []settlement

				if pois, settlements, err = parseActivity(data); err == nil {
					if os.MkdirAll(filepath.Dir(cachePath), 0o755) == nil {
						_ = os.WriteFile(cachePath, data, 0o644)
					}

					return pois, settlements, nil
				}
			}

			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}

			errs = append(errs, err)
		}

		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(15 * time.Second):
		}
	}

	return nil, nil, errors.Join(errs...)
}

func downloadActivity(ctx context.Context, endpoint string, tile grid.BoundingBox) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()

	body := url.Values{"data": {overpassQuery(tile)}}.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", nominatimUserAgent)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("map data service returned HTTP %d", resp.StatusCode)
	}

	return io.ReadAll(io.LimitReader(resp.Body, 512<<20))
}

func parseActivity(data []byte) ([]latLon, []settlement, error) {
	var parsed struct {
		Remark   string `json:"remark"`
		Elements []struct {
			Lat    float64           `json:"lat"`
			Lon    float64           `json:"lon"`
			Center *latLonJSON       `json:"center"`
			Tags   map[string]string `json:"tags"`
		} `json:"elements"`
	}

	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&parsed); err != nil {
		return nil, nil, fmt.Errorf("decoding map data: %w", err)
	}

	// Overpass reports timeouts and memory limits in "remark" with partial data.
	if strings.Contains(parsed.Remark, "error") {
		return nil, nil, fmt.Errorf("map data service: %s", parsed.Remark)
	}

	var (
		pois        []latLon
		settlements []settlement
	)

	for _, e := range parsed.Elements {
		p := latLon{e.Lat, e.Lon}
		if e.Center != nil {
			p = latLon{e.Center.Lat, e.Center.Lon}
		}

		if p.lat == 0 && p.lon == 0 {
			continue
		}

		if w, ok := settlementWeights[e.Tags["place"]]; ok {
			settlements = append(settlements, settlement{p, w})
			continue
		}

		pois = append(pois, p)
	}

	return pois, settlements, nil
}

type latLonJSON struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// overpassQuery selects business-like features (as points) and settlements in
// tile. Bounding-box queries are much faster than boundary-area queries; the
// boundary is applied locally afterwards.
func overpassQuery(tile grid.BoundingBox) string {
	filter := fmt.Sprintf("(%f,%f,%f,%f)", tile.MinLat, tile.MinLon, tile.MaxLat, tile.MaxLon)

	amenities := "restaurant|cafe|fast_food|bar|pub|bank|pharmacy|dentist|doctors|clinic|hospital|veterinary|" +
		"fuel|car_wash|car_rental|childcare|kindergarten|driving_school|marketplace|cinema|theatre|nightclub|" +
		"events_venue|gym|spa|beauty|ice_cream|food_court|post_office"

	return "[out:json][timeout:180];" +
		"(" +
		`nwr["shop"]` + filter + ";" +
		`nwr["office"]` + filter + ";" +
		`nwr["craft"]` + filter + ";" +
		`nwr["healthcare"]` + filter + ";" +
		`nwr["amenity"~"^(` + amenities + `)$"]` + filter + ";" +
		`nwr["tourism"~"^(hotel|motel|guest_house|hostel)$"]` + filter + ";" +
		`nwr["leisure"~"^(fitness_centre|sports_centre)$"]` + filter + ";" +
		");out skel center qt;" +
		`node["place"~"^(city|town|village|suburb|neighbourhood|quarter|hamlet)$"]` + filter + ";out qt;"
}

// cellPlan is the chosen search points for one place and how much of the
// place's mapped activity they cover.
type cellPlan struct {
	points      []grid.Point
	busyCells   int // squares with business activity
	usedCells   int // of those, how many are searched
	poisTotal   int
	poisCovered int
	fallback    bool // no activity data; even grid used
}

func (p cellPlan) coveragePct() float64 {
	return percent(p.poisCovered, p.poisTotal)
}

type busyCell struct {
	row, col int
	pois     int
	weight   int
}

// planCells bins activity into deepCellKm squares, keeps the busy ones and
// picks the busiest until maxPoints searches are used. Dense squares are
// split into four smaller squares searched at a closer zoom.
func planCells(a *placeArea, pois []latLon, settlements []settlement, maxPoints int) cellPlan {
	b := a.bbox
	latStep := deepCellKm / 111.32
	lonStep := deepCellKm / (111.32 * math.Max(math.Cos((b.MinLat+b.MaxLat)/2*math.Pi/180), 1e-6))

	cells := map[[2]int]*busyCell{}

	at := func(p latLon) *busyCell {
		if !a.contains(p.lat, p.lon) {
			return nil
		}

		key := [2]int{int((p.lat - b.MinLat) / latStep), int((p.lon - b.MinLon) / lonStep)}

		c, ok := cells[key]
		if !ok {
			c = &busyCell{row: key[0], col: key[1]}
			cells[key] = c
		}

		return c
	}

	plan := cellPlan{}

	for _, p := range pois {
		if c := at(p); c != nil {
			c.pois++
			plan.poisTotal++
		}
	}

	for _, s := range settlements {
		if c := at(s.latLon); c != nil && s.weight > c.weight {
			c.weight = s.weight
		}
	}

	var busy []*busyCell

	for _, c := range cells {
		if c.pois >= busyMinPOIs || c.weight >= settlementMin {
			busy = append(busy, c)
		}
	}

	sort.Slice(busy, func(i, j int) bool {
		si, sj := busy[i].pois+busy[i].weight, busy[j].pois+busy[j].weight
		if si != sj {
			return si > sj
		}

		if busy[i].row != busy[j].row {
			return busy[i].row < busy[j].row
		}

		return busy[i].col < busy[j].col
	})

	plan.busyCells = len(busy)

	for _, c := range busy {
		left := maxPoints - len(plan.points)
		if left <= 0 {
			break
		}

		lat := b.MinLat + (float64(c.row)+0.5)*latStep
		lon := b.MinLon + (float64(c.col)+0.5)*lonStep

		if c.pois >= denseMinPOIs && left >= 4 {
			for _, d := range [][2]float64{{-1, -1}, {-1, 1}, {1, -1}, {1, 1}} {
				plan.points = append(plan.points, grid.Point{Lat: lat + d[0]*latStep/4, Lon: lon + d[1]*lonStep/4, Zoom: denseZoom})
			}
		} else {
			plan.points = append(plan.points, grid.Point{Lat: lat, Lon: lon, Zoom: deepZoom})
		}

		plan.usedCells++
		plan.poisCovered += c.pois
	}

	return plan
}

// evenGridPlan is the fallback when activity data is unavailable: an even grid
// over the bounding box, keeping only squares whose centre is inside the place.
func evenGridPlan(a *placeArea, maxPoints int) cellPlan {
	cellKm, zoom := gridSettingsFor(a.bbox, maxPoints)

	plan := cellPlan{fallback: true}

	for _, c := range grid.GenerateCells(a.bbox, cellKm) {
		if a.contains(c.Lat, c.Lon) {
			plan.points = append(plan.points, grid.Point{Lat: c.Lat, Lon: c.Lon, Zoom: zoom})
		}
	}

	plan.busyCells = len(plan.points)
	plan.usedCells = len(plan.points)

	return plan
}

func writePointsFile(path string, points []grid.Point) error {
	var b strings.Builder

	for _, p := range points {
		b.WriteString(strconv.FormatFloat(p.Lat, 'f', 6, 64) + "," + strconv.FormatFloat(p.Lon, 'f', 6, 64) + "," + strconv.Itoa(p.Zoom) + "\n")
	}

	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// areaReport tells the user what the map analysis decided for one place.
type areaReport struct {
	Place       string  `json:"place"`
	Squares     int     `json:"squares"`
	Searches    int     `json:"searches"`
	BusySquares int     `json:"busy_squares"`
	Mapped      int     `json:"mapped"`
	CoveragePct float64 `json:"coverage_pct"`
	Fallback    bool    `json:"fallback"`
}

type deepRun struct {
	pi   int
	area *placeArea
	plan cellPlan
}

// runDeepSearch analyses each place's map, searches only its busy squares and
// merges the results (inside the place boundaries, without duplicates) into
// results.csv. ok is false if the job failed or was cancelled.
func runDeepSearch(ctx context.Context, j *job, spec searchSpec, sp scrapeParams, jobDir string) (string, bool) {
	var (
		runs    []deepRun
		skipped []string
		reports []areaReport
	)

	terms := 0
	for _, s := range spec.services {
		terms += len(s.Terms)
	}

	for pi, place := range spec.places {
		setStep(j, statusLocating, fmt.Sprintf("Analysing the map of %s (%d of %d)", place, pi+1, len(spec.places)))

		// Nominatim's usage policy allows at most one request per second.
		if pi > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}

		area, err := locatePlace(ctx, place)
		if ctx.Err() != nil {
			cancelJob(j)
			return "", false
		}

		if err != nil {
			skipped = append(skipped, place)
			continue
		}

		var plan cellPlan

		pois, settlements, err := fetchActivity(ctx, area, func(done, total int) {
			if total > 1 {
				setStep(j, statusLocating, fmt.Sprintf("Reading map data for %s: part %d of %d", place, done+1, total))
			}
		})

		switch {
		case ctx.Err() != nil:
			cancelJob(j)
			return "", false
		case err != nil || len(pois)+len(settlements) == 0:
			plan = evenGridPlan(area, sp.maxAreas)
		default:
			plan = planCells(area, pois, settlements, sp.maxAreas)
		}

		if len(plan.points) == 0 {
			skipped = append(skipped, place)
			continue
		}

		runs = append(runs, deepRun{pi: pi, area: area, plan: plan})
		reports = append(reports, areaReport{
			Place: place, Squares: plan.usedCells, Searches: len(plan.points) * terms, BusySquares: plan.busyCells,
			Mapped: plan.poisTotal, CoveragePct: plan.coveragePct(), Fallback: plan.fallback,
		})
	}

	if len(runs) == 0 {
		failJob(j, fmt.Errorf("none of the places could be found on the map: %s", strings.Join(skipped, "; ")))
		return "", false
	}

	total := 0
	for _, r := range reports {
		total += r.Searches
	}

	mu.Lock()
	j.Skipped = skipped
	j.Areas = reports
	j.Progress = &progress{SearchesTotal: total}
	mu.Unlock()

	files := make([]string, 0, len(runs))
	areas := make([]*placeArea, 0, len(runs))

	for i, r := range runs {
		setStep(j, statusScraping, fmt.Sprintf("Searching %s (place %d of %d, %d areas)", r.area.name, i+1, len(runs), r.plan.usedCells))

		name := "place" + strconv.Itoa(r.pi+1)
		pointsPath := filepath.Join(jobDir, "points-"+name+".txt")

		if err := writePointsFile(pointsPath, r.plan.points); err != nil {
			failJob(j, fmt.Errorf("cannot write search areas: %w", err))
			return "", false
		}

		psp := sp
		psp.queries = queryLines(spec, r.pi, false)
		psp.extraArgs = []string{"-grid-points", pointsPath}

		raw, ok := runScrape(ctx, j, psp, jobDir, name)
		if !ok {
			return "", false
		}

		files = append(files, raw)
		areas = append(areas, r.area)
	}

	merged := filepath.Join(jobDir, "results.csv")

	outside, err := mergeAreaResults(files, areas, merged)
	if err != nil {
		failJob(j, fmt.Errorf("merging results failed: %w", err))
		return "", false
	}

	mu.Lock()
	j.Outside = outside
	mu.Unlock()

	return merged, true
}

// mergeAreaResults combines one scraper CSV per place, drops businesses outside
// that place's boundary and duplicates, and writes outPath. It returns how many
// businesses were outside.
func mergeAreaResults(files []string, areas []*placeArea, outPath string) (int, error) {
	out, err := os.Create(outPath)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	w := csv.NewWriter(out)
	seen := map[string]bool{}
	outside := 0
	wroteHeader := false

	for fi, path := range files {
		in, err := os.Open(path)
		if err != nil {
			return outside, err
		}

		r := csv.NewReader(in)
		r.LazyQuotes = true

		header, err := r.Read()
		if err != nil {
			in.Close()
			continue
		}

		col := func(name string) int {
			for i, h := range header {
				if h == name {
					return i
				}
			}

			return -1
		}

		latCol, lonCol, placeIDCol, linkCol := col("latitude"), col("longitude"), col("place_id"), col("link")

		if !wroteHeader {
			if err := w.Write(header); err != nil {
				in.Close()
				return outside, err
			}

			wroteHeader = true
		}

		for {
			row, err := r.Read()
			if err != nil {
				break
			}

			lat, errLat := strconv.ParseFloat(cell(row, latCol), 64)
			lon, errLon := strconv.ParseFloat(cell(row, lonCol), 64)

			if errLat == nil && errLon == nil && !areas[fi].contains(lat, lon) {
				outside++
				continue
			}

			key := cell(row, placeIDCol)
			if key == "" {
				key = cell(row, linkCol)
			}

			if key != "" {
				if seen[key] {
					continue
				}

				seen[key] = true
			}

			if err := w.Write(row); err != nil {
				in.Close()
				return outside, err
			}
		}

		in.Close()
	}

	w.Flush()

	return outside, w.Error()
}
