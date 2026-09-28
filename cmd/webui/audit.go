// Website quality auditing: a deterministic, browser-free "fast audit" (HTTP
// + HTML parsing only) that scores a business website across five
// dimensions - technical, SEO, content, trust, and conversion - plus a
// simplified "opportunity" score that weighs website weakness against how
// established the business already is (review count/rating).
//
// This intentionally implements only the "Fast Audit" stage of a fuller
// website-auditing pipeline: no headless-browser rendering, Lighthouse
// performance metrics, screenshots, or vision-model visual/mobile analysis.
// Those are real, valuable signals but need a browser and, for the visual
// dimension, an LLM - a natural "Phase 2" on top of this deterministic base.
package main

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
)

const auditFetchTimeout = 10 * time.Second

// auditUserAgent mimics a real desktop browser so ordinary anti-bot rules
// don't reject the audit request and produce false "unreachable" findings.
const auditUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

var auditColumnHeaders = []string{
	"website_score", "technical_score", "seo_score", "content_score",
	"trust_score", "conversion_score", "opportunity_score", "audit_notes",
}

// genericSiteDomains are hosts that aren't a business's own website: social
// profiles, link-in-bio pages, free blog/site-builder subdomains, Google
// listing links, and directory/ordering platforms. Such a "website" scores 0.
var genericSiteDomains = []string{
	// social / messaging
	"facebook.com", "fb.com", "fb.me", "instagram.com", "twitter.com", "x.com", "tiktok.com",
	"youtube.com", "youtu.be", "linkedin.com", "pinterest.com", "threads.net", "wa.me",
	"whatsapp.com", "t.me", "snapchat.com",
	// link-in-bio
	"linktr.ee", "beacons.ai", "bio.link", "carrd.co", "taplink.cc", "linkin.bio",
	// free blog / site-builder subdomains
	"blogspot.com", "blogger.com", "wordpress.com", "wixsite.com", "weebly.com", "weeblysite.com",
	"godaddysites.com", "square.site", "sites.google.com", "business.site", "jimdosite.com",
	"webnode.com", "strikingly.com", "mystrikingly.com", "tumblr.com", "medium.com", "site123.me",
	"yolasite.com", "ueniweb.com", "company.site",
	// Google listing links
	"g.page", "goo.gl", "google.com",
	// directories / ordering platforms
	"yelp.com", "tripadvisor.com", "doordash.com", "ubereats.com", "grubhub.com", "opentable.com",
	"toasttab.com", "order.online", "menufy.com", "seamless.com", "zomato.com", "swiggy.com",
	"justdial.com", "clover.com", "chownow.com", "slicelife.com",
}

var (
	ctaKeywords = []string{
		"book now", "book appointment", "book online", "make an appointment",
		"call now", "get a quote", "get quote", "request a quote", "request consultation",
		"contact us", "order online", "reserve a table", "schedule",
		"whatsapp", "buy now", "shop now", "get started", "free quote",
	}
	bookingKeywords = []string{"book", "appointment", "reservation", "reserve", "schedule", "booking"}
	reviewKeywords  = []string{"testimonial", "review", "what our customers say", "customers say"}
	staleYearWords  = []string{"2019", "2020", "2021", "2022", "covid", "coronavirus"}

	copyrightYearRe = regexp.MustCompile(`(?:©|copyright|\(c\))\s*(\d{4})`)
)

// websiteAudit holds the deterministic quality/opportunity scores (0-100)
// for a single business website.
type websiteAudit struct {
	Reachable        bool
	Generic          bool // not the business's own site (social/free builder/directory)
	TechnicalScore   int
	SEOScore         int
	ContentScore     int
	TrustScore       int
	ConversionScore  int
	WebsiteScore     int
	OpportunityScore int
	Findings         []string
}

// genericSiteAudit scores a generic/third-party "website" as the worst possible
// site without fetching it.
func genericSiteAudit(domain string) websiteAudit {
	return websiteAudit{
		Generic:  true,
		Findings: []string{fmt.Sprintf("generic/third-party page (%s), not the business's own website", domain)},
	}
}

// genericSiteDomain returns the matching genericSiteDomains entry for
// website's host, or "" if it looks like the business's own domain.
func genericSiteDomain(website string) string {
	return matchHost(website, genericSiteDomains)
}

// matchHost returns the first domain that equals rawURL's host or is a parent
// domain of it (so "x.com" matches "www.x.com" but not "box.com").
func matchHost(rawURL string, domains []string) string {
	u, err := url.Parse(normalizeAuditURL(strings.TrimSpace(rawURL)))
	if err != nil {
		return ""
	}

	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}

	for _, d := range domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return d
		}
	}

	return ""
}

// auditWebsite fetches url and scores it. Unreachable/broken sites score 0
// (the worst possible website - a strong lead signal in its own right).
func auditWebsite(ctx context.Context, rawURL string) websiteAudit {
	a := websiteAudit{}

	client := &http.Client{Timeout: auditFetchTimeout}

	reqCtx, cancel := context.WithTimeout(ctx, auditFetchTimeout)
	defer cancel()

	target := normalizeAuditURL(rawURL)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		a.Findings = append(a.Findings, "invalid website URL")
		return a
	}

	req.Header.Set("User-Agent", auditUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		a.Findings = append(a.Findings, "site did not respond (timeout or connection error)")
		return a
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		note := fmt.Sprintf("website returned HTTP %d", resp.StatusCode)
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			note += " (may be bot-protection blocking the audit, not necessarily a broken site - verify manually)"
		}

		a.Findings = append(a.Findings, note)

		return a
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 3<<20)) // cap at 3MB

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(body)))
	if err != nil {
		a.Findings = append(a.Findings, "could not parse page HTML")
		return a
	}

	doc.Url = resp.Request.URL

	a.Reachable = true
	a.score(reqCtx, doc, string(body), resp.Request.URL.Scheme == "https", client)

	return a
}

func (a *websiteAudit) score(ctx context.Context, doc *goquery.Document, rawHTML string, usesHTTPS bool, client *http.Client) {
	lowerHTML := strings.ToLower(rawHTML)

	title := strings.TrimSpace(doc.Find("title").First().Text())
	metaDesc, _ := doc.Find(`meta[name="description"]`).Attr("content")
	h1Count := doc.Find("h1").Length()
	hasViewport := doc.Find(`meta[name="viewport"]`).Length() > 0
	wordCount := len(strings.Fields(doc.Find("body").Text()))
	hasPhoneLink := doc.Find(`a[href^="tel:"]`).Length() > 0
	hasEmailLink := doc.Find(`a[href^="mailto:"]`).Length() > 0

	hasCTA := containsAny(lowerHTML, ctaKeywords)
	hasBooking := containsAny(lowerHTML, bookingKeywords)
	hasReviews := containsAny(lowerHTML, reviewKeywords)
	hasStaleWords := containsAny(lowerHTML, staleYearWords)
	hasSocial := false

	doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		href, _ := s.Attr("href")
		if isSocialOnly(href) {
			hasSocial = true
		}
	})

	hasStructuredData := strings.Contains(lowerHTML, "application/ld+json") &&
		(strings.Contains(lowerHTML, "localbusiness") || strings.Contains(lowerHTML, "\"organization\""))

	copyrightYear := 0
	if m := copyrightYearRe.FindStringSubmatch(lowerHTML); len(m) == 2 {
		copyrightYear, _ = strconv.Atoi(m[1])
	}

	baseURL := doc.Url
	hasRobots := baseURL != nil && urlExists(ctx, client, baseURL, "/robots.txt")
	hasSitemap := baseURL != nil && urlExists(ctx, client, baseURL, "/sitemap.xml")

	a.TechnicalScore = a.scoreTechnical(usesHTTPS, title, metaDesc, hasViewport, h1Count)
	a.SEOScore = a.scoreSEO(title, metaDesc, h1Count, hasRobots, hasSitemap, hasStructuredData)
	a.ContentScore = a.scoreContent(wordCount, copyrightYear, hasStaleWords)
	a.TrustScore = a.scoreTrust(hasPhoneLink, hasEmailLink, hasSocial, hasReviews)
	a.ConversionScore = a.scoreConversion(hasCTA, hasBooking, hasPhoneLink, hasEmailLink)

	a.WebsiteScore = clampScore(round(
		float64(a.TechnicalScore)*0.25 +
			float64(a.SEOScore)*0.20 +
			float64(a.ContentScore)*0.15 +
			float64(a.TrustScore)*0.15 +
			float64(a.ConversionScore)*0.25,
	))

	if len(a.Findings) > 3 {
		a.Findings = a.Findings[:3]
	}
}

func (a *websiteAudit) scoreTechnical(usesHTTPS bool, title, metaDesc string, hasViewport bool, h1Count int) int {
	score := 100

	if !usesHTTPS {
		score -= 25
		a.Findings = append(a.Findings, "no HTTPS")
	}

	if title == "" {
		score -= 15
		a.Findings = append(a.Findings, "missing page title")
	}

	if metaDesc == "" {
		score -= 10
	}

	if !hasViewport {
		score -= 15
		a.Findings = append(a.Findings, "no mobile viewport tag (likely not mobile-friendly)")
	}

	if h1Count == 0 {
		score -= 10
	}

	return clampScore(score)
}

func (a *websiteAudit) scoreSEO(title, metaDesc string, h1Count int, hasRobots, hasSitemap, hasStructuredData bool) int {
	score := 100

	switch {
	case title == "":
		score -= 20
	case len(title) < 10 || len(title) > 70:
		score -= 10
	}

	if metaDesc == "" {
		score -= 20
		a.Findings = append(a.Findings, "missing meta description")
	}

	switch {
	case h1Count == 0:
		score -= 15
	case h1Count > 1:
		score -= 5
	}

	if !hasRobots {
		score -= 10
	}

	if !hasSitemap {
		score -= 10
	}

	if !hasStructuredData {
		score -= 15
		a.Findings = append(a.Findings, "no LocalBusiness structured data")
	}

	return clampScore(score)
}

func (a *websiteAudit) scoreContent(wordCount, copyrightYear int, hasStaleWords bool) int {
	score := 100

	switch {
	case wordCount < 100:
		score -= 50
		a.Findings = append(a.Findings, "very thin content (under 100 words)")
	case wordCount < 300:
		score -= 25
	case wordCount < 600:
		score -= 10
	}

	if copyrightYear > 0 && time.Now().Year()-copyrightYear >= 2 {
		score -= 15
		a.Findings = append(a.Findings, fmt.Sprintf("copyright year looks stale (%d)", copyrightYear))
	}

	if hasStaleWords {
		score -= 10
	}

	return clampScore(score)
}

func (a *websiteAudit) scoreTrust(hasPhoneLink, hasEmailLink, hasSocial, hasReviews bool) int {
	score := 100

	if !hasPhoneLink {
		score -= 30
		a.Findings = append(a.Findings, "no clickable phone number")
	}

	if !hasEmailLink {
		score -= 10
	}

	if !hasSocial {
		score -= 15
	}

	if !hasReviews {
		score -= 15
		a.Findings = append(a.Findings, "no reviews/testimonials shown on site")
	}

	return clampScore(score)
}

func (a *websiteAudit) scoreConversion(hasCTA, hasBooking, hasPhoneLink, hasEmailLink bool) int {
	score := 100

	if !hasCTA {
		score -= 40
		a.Findings = append(a.Findings, "no clear call-to-action found")
	}

	if !hasBooking {
		score -= 20
	}

	if !hasPhoneLink {
		score -= 20
	}

	if !hasEmailLink {
		score -= 20
	}

	return clampScore(score)
}

// applyOpportunity combines website weakness with how established the
// business already is (Google review count/rating) into an opportunity
// score: a poor website on a well-reviewed, established business is a much
// stronger lead than the same website on an unproven one.
func applyOpportunity(a websiteAudit, reviewCount int, reviewRating float64) websiteAudit {
	weakness := float64(100 - a.WebsiteScore)

	multiplier := 0.6
	switch {
	case reviewCount >= 100:
		multiplier = 1.3
	case reviewCount >= 30:
		multiplier = 1.1
	case reviewCount >= 5:
		multiplier = 1.0
	}

	score := weakness * multiplier

	switch {
	case reviewRating >= 4.5:
		score += 10
	case reviewRating > 0 && reviewRating < 3.0:
		score -= 10
	}

	a.OpportunityScore = clampScore(round(score))

	return a
}

func auditColumnValues(a *websiteAudit) []string {
	if a == nil {
		return []string{"", "", "", "", "", "", "", ""}
	}

	notes := strings.Join(a.Findings, "; ")
	if !a.Reachable && !a.Generic {
		notes = "unreachable: " + notes
	}

	return []string{
		strconv.Itoa(a.WebsiteScore),
		strconv.Itoa(a.TechnicalScore),
		strconv.Itoa(a.SEOScore),
		strconv.Itoa(a.ContentScore),
		strconv.Itoa(a.TrustScore),
		strconv.Itoa(a.ConversionScore),
		strconv.Itoa(a.OpportunityScore),
		notes,
	}
}

func normalizeAuditURL(raw string) string {
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return "https://" + raw
	}

	return raw
}

func urlExists(ctx context.Context, client *http.Client, base *url.URL, path string) bool {
	u := *base
	u.Path = path
	u.RawQuery = ""

	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}

	req.Header.Set("User-Agent", auditUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func containsAny(haystack string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}

	return false
}

func clampScore(v int) int {
	if v < 0 {
		return 0
	}

	if v > 100 {
		return 100
	}

	return v
}

func round(f float64) int {
	return int(math.Round(f))
}
