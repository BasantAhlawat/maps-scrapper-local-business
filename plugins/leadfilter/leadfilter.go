//go:build plugin
// +build plugin

// Package main implements a custom scrapemate.ResultWriter plugin that only
// keeps "opportunity" leads (missing website, missing phone, low review count
// and/or low rating) before delegating to a CSV or JSON writer.
//
// Build (must be built with the exact same Go toolchain/module versions as
// the google-maps-scraper binary that will load it, and on Linux/macOS since
// Go plugins are not supported on Windows):
//
//	CGO_ENABLED=1 go build -buildmode=plugin -tags=plugin -o leadfilter.so ./plugins/leadfilter
//
// Run:
//
//	./google-maps-scraper -input queries.txt -writer /path/to/plugins:LeadFilterWriter
//
// Configuration is passed via environment variables (the -writer flag only
// accepts a directory and a symbol name, so there is no room for CLI flags):
//
//	GMAPS_FILTER_OUTPUT       output file path (default "filtered_results.csv")
//	GMAPS_FILTER_FORMAT       "csv" or "json" (default "csv")
//	GMAPS_FILTER_NO_WEBSITE   "true" to flag entries with no website
//	GMAPS_FILTER_NO_PHONE     "true" to flag entries with no phone number
//	GMAPS_FILTER_HAS_PHONE    "true" to flag entries that DO have a phone number
//	GMAPS_FILTER_MAX_REVIEWS  flag entries with review_count <= N (unset = disabled)
//	GMAPS_FILTER_MAX_RATING   flag entries with 0 < review_rating <= N (unset = disabled)
//	GMAPS_FILTER_MATCH_ALL    "true" = entry must match every enabled condition (AND),
//	                          default is "false" = any enabled condition is enough (OR)
//
// If none of the criteria env vars are set, every entry is kept (pass-through).
package main

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/gosom/google-maps-scraper/gmaps"
	"github.com/gosom/scrapemate"
	"github.com/gosom/scrapemate/adapters/writers/csvwriter"
	"github.com/gosom/scrapemate/adapters/writers/jsonwriter"
)

// LeadFilterWriter is the exported symbol loaded by google-maps-scraper's
// `-writer <dir>:LeadFilterWriter` flag.
var LeadFilterWriter scrapemate.ResultWriter = newLeadFilterWriter()

type criteria struct {
	noWebsite    bool
	noPhone      bool
	requirePhone bool
	maxReviews   int     // -1 disables the check
	maxRating    float64 // -1 disables the check
	matchAll     bool
}

type leadFilterWriter struct {
	inner scrapemate.ResultWriter
	crit  criteria
}

func newLeadFilterWriter() scrapemate.ResultWriter {
	outPath := envOr("GMAPS_FILTER_OUTPUT", "filtered_results.csv")

	f, err := os.Create(outPath)
	if err != nil {
		panic(fmt.Errorf("leadfilter plugin: cannot create output file %q: %w", outPath, err))
	}

	var inner scrapemate.ResultWriter
	if strings.EqualFold(envOr("GMAPS_FILTER_FORMAT", "csv"), "json") {
		inner = jsonwriter.NewJSONWriter(f)
	} else {
		inner = csvwriter.NewCsvWriter(csv.NewWriter(f))
	}

	return &leadFilterWriter{
		inner: inner,
		crit: criteria{
			noWebsite:    envBool("GMAPS_FILTER_NO_WEBSITE"),
			noPhone:      envBool("GMAPS_FILTER_NO_PHONE"),
			requirePhone: envBool("GMAPS_FILTER_HAS_PHONE"),
			maxReviews:   envInt("GMAPS_FILTER_MAX_REVIEWS", -1),
			maxRating:    envFloat("GMAPS_FILTER_MAX_RATING", -1),
			matchAll:     envBool("GMAPS_FILTER_MATCH_ALL"),
		},
	}
}

// Run consumes scraped results, drops entries that don't match the
// configured criteria, and forwards the rest to the wrapped writer.
func (w *leadFilterWriter) Run(ctx context.Context, in <-chan scrapemate.Result) error {
	filtered := make(chan scrapemate.Result)

	errCh := make(chan error, 1)

	go func() {
		errCh <- w.inner.Run(ctx, filtered)
	}()

	for result := range in {
		out, keep, err := w.filterResult(result)
		if err != nil {
			close(filtered)
			<-errCh

			return err
		}

		if !keep {
			continue
		}

		select {
		case filtered <- out:
		case <-ctx.Done():
			close(filtered)
			<-errCh

			return ctx.Err()
		}
	}

	close(filtered)

	return <-errCh
}

// filterResult applies the criteria to a single scrapemate.Result, preserving
// whether the original payload was a single entry or a slice of entries.
func (w *leadFilterWriter) filterResult(result scrapemate.Result) (scrapemate.Result, bool, error) {
	switch data := result.Data.(type) {
	case *gmaps.Entry:
		if !w.matches(data) {
			return scrapemate.Result{}, false, nil
		}

		return result, true, nil
	case []*gmaps.Entry:
		kept := make([]*gmaps.Entry, 0, len(data))

		for _, e := range data {
			if w.matches(e) {
				kept = append(kept, e)
			}
		}

		if len(kept) == 0 {
			return scrapemate.Result{}, false, nil
		}

		return scrapemate.Result{Job: result.Job, Data: kept}, true, nil
	case []any:
		kept := make([]any, 0, len(data))

		for _, item := range data {
			e, ok := item.(*gmaps.Entry)
			if !ok {
				return scrapemate.Result{}, false, fmt.Errorf("leadfilter plugin: cannot cast %T to *gmaps.Entry", item)
			}

			if w.matches(e) {
				kept = append(kept, e)
			}
		}

		if len(kept) == 0 {
			return scrapemate.Result{}, false, nil
		}

		return scrapemate.Result{Job: result.Job, Data: kept}, true, nil
	default:
		return scrapemate.Result{}, false, fmt.Errorf("leadfilter plugin: unexpected result data type %T", data)
	}
}

// matches reports whether the entry should be kept, based on the enabled
// criteria combined with OR (any) or AND (matchAll) semantics.
func (w *leadFilterWriter) matches(e *gmaps.Entry) bool {
	var conditions []bool

	if w.crit.noWebsite {
		conditions = append(conditions, strings.TrimSpace(e.WebSite) == "")
	}

	if w.crit.noPhone {
		conditions = append(conditions, strings.TrimSpace(e.Phone) == "")
	}

	if w.crit.requirePhone {
		conditions = append(conditions, strings.TrimSpace(e.Phone) != "")
	}

	if w.crit.maxReviews >= 0 {
		conditions = append(conditions, e.ReviewCount <= w.crit.maxReviews)
	}

	if w.crit.maxRating >= 0 {
		conditions = append(conditions, e.ReviewRating > 0 && e.ReviewRating <= w.crit.maxRating)
	}

	if len(conditions) == 0 {
		return true
	}

	if w.crit.matchAll {
		for _, c := range conditions {
			if !c {
				return false
			}
		}

		return true
	}

	for _, c := range conditions {
		if c {
			return true
		}
	}

	return false
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return def
}

func envBool(key string) bool {
	v, _ := strconv.ParseBool(os.Getenv(key))
	return v
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}

	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}

	return n
}

func envFloat(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}

	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}

	return f
}
