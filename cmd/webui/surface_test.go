package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

const oldSiteHTML = `<HTML><HEAD><TITLE>Joe's Plumbing</TITLE>
<META NAME="GENERATOR" CONTENT="Microsoft FrontPage 4.0"></HEAD>
<BODY BGCOLOR="#FFFF00" LINK="#0000FF" VLINK="#FF0000">
<CENTER><TABLE WIDTH="800" CELLPADDING="2"><TR><TD WIDTH="200" VALIGN="top">
<FONT FACE="Times New Roman" COLOR="#FF0000">Welcome!</FONT></TD></TR></TABLE></CENTER>
<P>Copyright 2009 Joe's Plumbing</P></BODY></HTML>`

const modernSiteHTML = `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Joe's Plumbing | 24/7 Plumbers</title>
<link rel="stylesheet" href="/app.css">
<link href="https://fonts.googleapis.com/css2?family=Inter" rel="stylesheet"></head>
<body><header><nav>Home</nav></header><main><section><h1>Fast plumbing repairs</h1></section></main>
<footer>&copy; 2026 Joe's Plumbing</footer></body></html>`

func serveHTML(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	return srv
}

func TestScanSurface(t *testing.T) {
	wixExpired := `<html><head><title>Wix</title></head><body><h2>Looks like this domain isn't connected to a website yet!</h2></body></html>`
	parked := `<html><body><h1>example.com</h1><p>This domain may be for sale!</p></body></html>`

	cases := []struct {
		name, website, want string
	}{
		{"instagram link", "https://www.instagram.com/joes.plumbing/", surfaceGeneric},
		{"blogspot link", "http://joesplumbing.blogspot.com", surfaceGeneric},
		{"wix not connected", serveHTML(t, http.StatusOK, wixExpired).URL, surfaceExpired},
		{"parked domain", serveHTML(t, http.StatusOK, parked).URL, surfaceExpired},
		{"broken homepage", serveHTML(t, http.StatusNotFound, "not found").URL, surfaceExpired},
		{"bot protection", serveHTML(t, http.StatusForbidden, "denied").URL, surfaceUnknown},
		{"old frontpage site", serveHTML(t, http.StatusOK, oldSiteHTML).URL, surfaceOutdated},
		{"modern site", serveHTML(t, http.StatusOK, modernSiteHTML).URL, surfaceOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := scanSurface(context.Background(), tc.website)
			if got.Result != tc.want {
				t.Errorf("result = %q, want %q (score %d, issues %v)", got.Result, tc.want, got.DesignScore, got.Issues)
			}
		})
	}
}

func TestWeakWebsiteFilter(t *testing.T) {
	cols := columns{website: 0, hasWebsite: true}
	op := filterOp{kind: "weak_website", connector: "and", surface: map[string]bool{surfaceExpired: true, surfaceOutdated: true}}
	crit := filterCriteria{ops: []filterOp{op}, surfaceScan: true}
	row := []string{"https://example.com"}

	for result, want := range map[string]bool{
		surfaceExpired: true, surfaceOutdated: true, surfaceGeneric: false, surfaceOK: false, surfaceUnknown: false,
	} {
		if got := matchesCriteria(row, crit, cols, nil, &surfaceScan{Result: result}); got != want {
			t.Errorf("%s: matches = %v, want %v", result, got, want)
		}
	}

	if matchesCriteria([]string{""}, crit, cols, nil, nil) {
		t.Error("row without a website should not match weak_website")
	}
}
