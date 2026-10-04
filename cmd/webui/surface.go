package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
)

// Surface scan: one GET of the homepage HTML, no sub-pages or assets.

const (
	surfaceFetchTimeout = 8 * time.Second
	surfaceMaxBody      = 1 << 20

	// outdatedDesignScore is the design score at or below which a site counts as old/unmanaged.
	outdatedDesignScore = 60

	surfaceGeneric  = "generic"
	surfaceExpired  = "expired"
	surfaceOutdated = "outdated"
	surfaceOK       = "ok"
	surfaceUnknown  = "unknown"
)

var surfaceResultLabels = map[string]string{
	surfaceGeneric:  "generic link (social/free page)",
	surfaceExpired:  "expired / parked / broken",
	surfaceOutdated: "old or unmanaged design",
	surfaceOK:       "looks ok",
	surfaceUnknown:  "could not check (blocked)",
}

// parkingHosts serve domain-for-sale or parking pages after a redirect.
var parkingHosts = []string{
	"sedoparking.com", "sedo.com", "parkingcrew.net", "bodis.com", "dan.com", "afternic.com",
	"hugedomains.com", "above.com", "parklogic.com", "undeveloped.com", "domainmarket.com",
	"buydomains.com", "uniregistry.com", "namebright.com", "skenzo.com", "parked.com",
}

// expiredPagePhrases appear on expired builder sites, parked domains and
// suspended hosting accounts.
var expiredPagePhrases = []string{
	// Wix
	"isn't connected to a website yet", "isn’t connected to a website yet", "domain isn't connected",
	"domain isn’t connected", "this site was deleted", "this site is no longer available",
	"premium plan has expired",
	// Squarespace / Weebly / Shopify / GoDaddy builder
	"website expired", "this website has expired", "this site has expired",
	"this shop is currently unavailable",
	// registrars / parking
	"this domain has expired", "domain has expired", "domain name has expired",
	"this domain is for sale", "buy this domain", "this domain may be for sale",
	"parked free, courtesy of godaddy", "renew this domain", "future home of something quite cool",
	// hosting
	"account has been suspended", "this account has been suspended", "bandwidth limit exceeded",
	"default web site page", "apache2 ubuntu default page", "<h1>welcome to nginx!</h1>",
	"<title>index of /", "<h1>it works!</h1>",
}

// shortPagePhrases only count on small pages, since real sites can mention them.
var shortPagePhrases = []string{
	"site not found", "domain is for sale", "is for sale!", "expired domain", "parked domain",
	"domain parking", "account suspended", "website is currently unavailable", "store is unavailable",
	"coming soon", "under construction",
}

const shortPageBytes = 30_000

var (
	obsoleteTagsSelector = "font, center, marquee, blink, frameset, frame, big, tt, basefont, applet"
	presentationalAttrs  = "[bgcolor], [background], body[link], body[vlink], body[alink], table[cellpadding], td[valign], td[width]"
	fixedWidthRe         = regexp.MustCompile(`[^-]width\s*:\s*(?:7[2-9]\d|8\d\d|9[0-8]\d)px`)
	tableWidthRe         = regexp.MustCompile(`<table[^>]*width\s*=\s*["']?(?:7[2-9]\d|8\d\d|9[0-8]\d)\b`)
	harshColorRe         = regexp.MustCompile(`\b(?:bgcolor|color|text|link|vlink|alink)\s*=\s*["']?\s*(?:#?(?:ff0000|00ff00|0000ff|ffff00|ff00ff|00ffff)|red|lime|blue|yellow|fuchsia|aqua)["'\s>]`)
	jqueryOldRe          = regexp.MustCompile(`jquery[.-]?(?:1\.\d+|2\.\d+)(?:\.\d+)?(?:\.min)?\.js`)
	surfaceCopyrightRe   = regexp.MustCompile(`(?:©|&copy;|copyright|\(c\))\s*(?:\d{4}\s*[-–]\s*)?(\d{4})`)
	oldGenerators        = []string{"frontpage", "dreamweaver", "iweb", "microsoft word", "publisher", "homestead", "netobjects", "adobe golive", "web.com sitebuilder"}
	webFontMarkers       = []string{"fonts.googleapis.com", "fonts.gstatic.com", "@font-face", "use.typekit", "typekit.net", "fonts.bunny.net", "fontawesome", ".woff"}
	defaultFontMarkers   = []string{"times new roman", "comic sans", "verdana", "arial", "helvetica", "tahoma", "courier"}
	oldPageMarkers       = []string{"best viewed in", "best viewed with", "under construction", "visitor counter", "hit counter", "you are visitor", "macromedia", "get adobe flash"}
)

// surfaceScan is the quick verdict for one business website.
type surfaceScan struct {
	Result      string
	DesignScore int // -1 when the page could not be inspected
	Issues      []string
}

// scanSurface checks a website for a generic link, an expired/parked/broken
// domain, and an old or unmanaged design, using only the homepage HTML.
func scanSurface(ctx context.Context, website string) surfaceScan {
	website = strings.TrimSpace(website)

	if domain := genericSiteDomain(website); domain != "" {
		return surfaceScan{Result: surfaceGeneric, DesignScore: -1, Issues: []string{"website is a " + domain + " page, not the business's own site"}}
	}

	target := normalizeAuditURL(website)

	resp, body, err := fetchHomepage(ctx, target)
	if err != nil && strings.HasPrefix(target, "https://") && !isDNSNotFound(err) && !isCertError(err) {
		// Many old sites never set up HTTPS at all.
		if r2, b2, err2 := fetchHomepage(ctx, "http://"+strings.TrimPrefix(target, "https://")); err2 == nil {
			resp, body, err = r2, b2, nil
		}
	}

	if err != nil {
		if ctx.Err() != nil {
			return surfaceScan{Result: surfaceUnknown, DesignScore: -1}
		}

		return surfaceScan{Result: surfaceExpired, DesignScore: -1, Issues: []string{describeFetchError(err)}}
	}

	if host := strings.ToLower(resp.Request.URL.Hostname()); matchesAnyHost(host, parkingHosts) {
		return surfaceScan{Result: surfaceExpired, DesignScore: -1, Issues: []string{"redirects to a domain parking / for-sale page (" + host + ")"}}
	}

	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		return surfaceScan{Result: surfaceUnknown, DesignScore: -1, Issues: []string{fmt.Sprintf("HTTP %d - probably bot protection, check manually", resp.StatusCode)}}
	case resp.StatusCode >= 400:
		return surfaceScan{Result: surfaceExpired, DesignScore: -1, Issues: []string{fmt.Sprintf("homepage returns HTTP %d (broken)", resp.StatusCode)}}
	}

	lower := strings.ToLower(body)

	if phrase := expiredPhrase(lower); phrase != "" {
		return surfaceScan{Result: surfaceExpired, DesignScore: -1, Issues: []string{fmt.Sprintf("expired / parked / placeholder page (%q)", phrase)}}
	}

	score, issues := scoreDesign(body, lower, resp.Request.URL.Scheme == "https")

	s := surfaceScan{Result: surfaceOK, DesignScore: score, Issues: issues}
	if score <= outdatedDesignScore {
		s.Result = surfaceOutdated
	}

	return s
}

func fetchHomepage(ctx context.Context, target string) (*http.Response, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, surfaceFetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return nil, "", err
	}

	req.Header.Set("User-Agent", auditUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")

	resp, err := (&http.Client{Timeout: surfaceFetchTimeout}).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, surfaceMaxBody))
	if err != nil && len(body) == 0 {
		return nil, "", err
	}

	return resp, string(body), nil
}

func isDNSNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

func isCertError(err error) bool {
	var invalid x509.CertificateInvalidError
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError

	return errors.As(err, &invalid) || errors.As(err, &unknown) || errors.As(err, &hostname)
}

func describeFetchError(err error) string {
	switch {
	case isDNSNotFound(err):
		return "domain does not exist (likely expired or never renewed)"
	case isCertError(err):
		return "SSL certificate expired or invalid (browsers show a security warning)"
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Timeout"):
		return "site did not respond in time"
	default:
		return "site could not be reached (connection failed)"
	}
}

func matchesAnyHost(host string, domains []string) bool {
	for _, d := range domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}

	return false
}

func expiredPhrase(lower string) string {
	for _, p := range expiredPagePhrases {
		if strings.Contains(lower, p) {
			return p
		}
	}

	if len(lower) > shortPageBytes {
		return ""
	}

	for _, p := range shortPagePhrases {
		if strings.Contains(lower, p) {
			return p
		}
	}

	return ""
}

// scoreDesign rates how modern and maintained the page looks from its HTML/CSS
// alone (100 = modern). Each signal of an old or unmanaged site deducts points.
func scoreDesign(body, lower string, usesHTTPS bool) (int, []string) {
	score := 100

	var issues []string

	deduct := func(points int, issue string) {
		score -= points
		issues = append(issues, issue)
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		return 0, []string{"page HTML could not be read"}
	}

	hasViewport := doc.Find(`meta[name="viewport"]`).Length() > 0
	if !hasViewport {
		deduct(25, "not mobile-friendly (no viewport tag)")
	}

	if n := doc.Find(obsoleteTagsSelector).Length(); n > 0 {
		deduct(15, fmt.Sprintf("uses obsolete HTML tags like <font>/<center>/<marquee> (%d)", n))
	}

	semantic := doc.Find("header, nav, main, footer, section, article").Length()
	if doc.Find("table table, table[width], td[width]").Length() > 0 && semantic == 0 {
		deduct(15, "table-based page layout")
	}

	if doc.Find(presentationalAttrs).Length() > 2 {
		deduct(10, "styling done with old HTML attributes (bgcolor, cellpadding...)")
	}

	if doc.Find(`embed[src*=".swf"], object[data*=".swf"], param[value*=".swf"], [type="application/x-shockwave-flash"]`).Length() > 0 {
		deduct(20, "uses Flash")
	}

	if strings.HasPrefix(strings.TrimSpace(lower), "<!doctype html public") || !strings.Contains(lower[:min(len(lower), 1024)], "<!doctype") {
		deduct(10, "old or missing doctype (HTML4/XHTML)")
	}

	styleLen := 0
	doc.Find("style").Each(func(_ int, s *goquery.Selection) { styleLen += len(s.Text()) })
	stylesheets := doc.Find(`link[rel~="stylesheet"]`).Length()

	if stylesheets == 0 && styleLen < 500 {
		deduct(15, "almost no CSS styling")
	}

	if !containsAny(lower, webFontMarkers) {
		switch {
		case strings.Contains(lower, "comic sans"):
			deduct(15, "uses Comic Sans")
		case containsAny(lower, defaultFontMarkers) || stylesheets == 0:
			deduct(10, "only basic default fonts (Times/Arial/Verdana), no web fonts")
		}
	}

	// A responsive page can use 960px containers; only non-responsive pages are fixed-width.
	if tableWidthRe.MatchString(lower) || (!hasViewport && fixedWidthRe.MatchString(lower)) {
		deduct(10, "fixed-width desktop layout (~800-980px)")
	}

	if n := len(harshColorRe.FindAllString(lower, 5)); n >= 2 {
		deduct(10, "harsh primary colors (pure red/blue/yellow)")
	}

	if gen, ok := doc.Find(`meta[name="generator"]`).Attr("content"); ok && containsAny(strings.ToLower(gen), oldGenerators) {
		deduct(15, "built with an outdated editor ("+strings.TrimSpace(gen)+")")
	}

	if jqueryOldRe.MatchString(lower) {
		deduct(5, "old jQuery version")
	}

	if containsAny(lower, oldPageMarkers) {
		deduct(10, "old-web elements (hit counter, 'best viewed in', under construction)")
	}

	if m := surfaceCopyrightRe.FindAllStringSubmatch(lower, -1); len(m) > 0 {
		year, _ := strconv.Atoi(m[len(m)-1][1])
		if now := time.Now().Year(); year > 1990 && year < now-3 {
			deduct(10, fmt.Sprintf("copyright year %d (not updated)", year))
		}
	}

	if !usesHTTPS {
		deduct(10, "no HTTPS")
	}

	return clampScore(score), issues
}
