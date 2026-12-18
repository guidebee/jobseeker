package scraper

import (
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/guidebee/jobseeker/internal/database"
	"gorm.io/gorm"
)

// Scraper handles job board scraping.
//
// Two transports are available:
//
//   - plain HTTP (default): fast and polite, and enough for LinkedIn's guest
//     API and for SEEK once the request comes from an address the CDN trusts;
//   - a rendered browser (UseBrowserFetcher): required for boards that answer
//     HTTP clients with a Cloudflare challenge instead of job cards.
//
// Parsing is transport-independent: each board parses an HTML string, so the
// same selectors serve both transports and cannot drift apart.
type Scraper struct {
	delay      time.Duration
	httpClient *http.Client
	fetcher    PageFetcher
	// maxAgeDays drops adverts older than this before they are stored, and is
	// also applied as each board's own date filter. 0 disables the cutoff.
	maxAgeDays int
}

// PageFetcher renders a page that plain HTTP cannot reach. It is satisfied by
// an adapter around pkg/puppeteer.Client (see cmd/jobseeker/scan.go).
type PageFetcher interface {
	FetchPage(url, waitSelector string) (*RenderedPage, error)
}

// RenderedPage is the HTML the browser produced for a URL.
type RenderedPage struct {
	HTML     string
	Title    string
	FinalURL string
	// Blocked reports that the site was still showing a bot challenge when the
	// HTML was captured, so HTML is the interstitial rather than job results.
	Blocked bool
}

// NewScraper creates a new scraper instance.
func NewScraper(delayMs int) *Scraper {
	return &Scraper{
		delay: time.Duration(delayMs) * time.Millisecond,
		httpClient: &http.Client{
			Timeout: 45 * time.Second,
		},
		maxAgeDays: maxJobAgeDays(),
	}
}

// DefaultMaxJobAgeDays is how old an advert may be and still be stored. The
// brief is "a week's ads, two weeks at the outside": a weekly scan that looks
// back a week covers the gap since the last run, and the two-week bound is the
// most a stale scan may reach back. Override with MAX_JOB_AGE_DAYS.
const DefaultMaxJobAgeDays = 7

// maxJobAgeDays reads MAX_JOB_AGE_DAYS (0 disables the cutoff).
func maxJobAgeDays() int {
	raw := strings.TrimSpace(os.Getenv("MAX_JOB_AGE_DAYS"))
	if raw == "" {
		return DefaultMaxJobAgeDays
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days < 0 {
		log.Printf("MAX_JOB_AGE_DAYS=%q is not a number of days — using %d", raw, DefaultMaxJobAgeDays)
		return DefaultMaxJobAgeDays
	}
	return days
}

// MaxAgeDays reports the cutoff in days (0 = no cutoff).
func (s *Scraper) MaxAgeDays() int { return s.maxAgeDays }

// UseBrowserFetcher enables browser rendering. Passing nil disables it.
func (s *Scraper) UseBrowserFetcher(f PageFetcher) { s.fetcher = f }

// BrowserEnabled reports whether rendered browser fetches are available.
func (s *Scraper) BrowserEnabled() bool { return s.fetcher != nil }

const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// Selectors for the job card each board renders. They are shared by the HTTP
// and browser paths, and by the wait selector handed to the browser so it knows
// when the list has finished rendering.
const (
	seekCardSelector     = "article[data-testid='job-card']"
	seekWaitSelector     = "article[data-testid='job-card']"
	indeedCardSelector   = "div.job_seen_beacon, li[data-jk], div.slider_container, td.resultContent"
	indeedWaitSelector   = "div.job_seen_beacon, li[data-jk]"
	linkedInCardSelector = "div.base-card"
)

// blockMarkers are phrases that only appear on a bot-check interstitial. They
// are deliberately specific: a normal Indeed page also loads Cloudflare's
// script, so matching on "challenge-platform" alone would reject good pages.
var blockMarkers = []string{
	"Just a moment...",
	"Attention Required! | Cloudflare",
	"Security Check - Indeed",
	"Additional Verification Required",
	"Enable JavaScript and cookies to continue",
	"Verifying you are human",
	"cf-challenge-running",
	"challenge-error-text",
}

// looksBlocked reports whether html is a bot-check page rather than content.
func looksBlocked(html string) bool {
	head := html
	if len(head) > 20000 {
		head = head[:20000] // markers live in the head/early body
	}
	for _, marker := range blockMarkers {
		if strings.Contains(head, marker) {
			return true
		}
	}
	return false
}

// boardHeaders returns the request headers that make a request look like a
// normal navigation on that board rather than a bare client.
func boardHeaders(rawURL string) map[string]string {
	headers := map[string]string{
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language":           "en-AU,en;q=0.9",
		"Upgrade-Insecure-Requests": "1",
		"Sec-Fetch-Dest":            "document",
		"Sec-Fetch-Mode":            "navigate",
		"Sec-Fetch-User":            "?1",
	}
	switch {
	case strings.Contains(rawURL, "indeed.com"):
		// Keep Indeed's headers minimal. Cloudflare refuses a request that claims
		// to be a same-origin navigation without the history to back it up:
		// adding Referer, Origin and Sec-Fetch-Site: same-origin to a bare GET
		// was answered 403 every time, while the same request with just
		// User-Agent, Accept and Accept-Language returned the results page.
		return map[string]string{
			"Accept":          headers["Accept"],
			"Accept-Language": headers["Accept-Language"],
		}
	case strings.Contains(rawURL, "seek.com"):
		headers["Referer"] = "https://www.seek.com.au/"
		headers["Origin"] = "https://www.seek.com.au"
		headers["Sec-Fetch-Site"] = "same-origin"
	case strings.Contains(rawURL, "linkedin.com"):
		headers["Referer"] = "https://www.linkedin.com/jobs/search/"
		headers["Sec-Fetch-Site"] = "same-origin"
	default:
		headers["Sec-Fetch-Site"] = "none"
	}
	return headers
}

// curlGet performs a GET with the system curl. Cloudflare's bot fingerprinting
// answers Go's TLS ClientHello with a 403 challenge while accepting curl's from
// the same address in the same second, so Indeed's plain-HTTP path falls back to
// curl when the Go client is refused.
func curlGet(target string) (body, finalURL string, status int, err error) {
	bin, err := exec.LookPath("curl")
	if err != nil {
		return "", "", 0, fmt.Errorf("curl not found: %w", err)
	}

	tmp, err := os.CreateTemp("", "jobseeker-curl-*.html")
	if err != nil {
		return "", "", 0, err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())

	cmd := exec.Command(bin, "-s", "-L", "-m", "45",
		"-A", browserUA,
		"-H", "Accept: text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"-H", "Accept-Language: en-AU,en;q=0.9",
		"-o", tmp.Name(),
		"-w", "%{http_code} %{url_effective}",
		target,
	)
	out, err := cmd.Output()
	if err != nil {
		return "", "", 0, err
	}

	parts := strings.SplitN(strings.TrimSpace(string(out)), " ", 2)
	status, _ = strconv.Atoi(parts[0])
	if len(parts) > 1 {
		finalURL = parts[1]
	}
	data, err := os.ReadFile(tmp.Name())
	if err != nil {
		return "", "", status, err
	}
	return string(data), finalURL, status, nil
}

// httpGet performs a GET with browser-like headers and returns the body, the
// final URL after redirects and the status code.
func (s *Scraper) httpGet(target string, extraHeaders map[string]string) (body, finalURL string, status int, err error) {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return "", "", 0, err
	}
	for k, v := range boardHeaders(target) {
		req.Header.Set(k, v)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", browserUA)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", resp.StatusCode, err
	}
	return string(data), resp.Request.URL.String(), resp.StatusCode, nil
}

// getWithRetry GETs a URL that the boards throttle, retrying the statuses they
// use to shed load: 429 (rate limited), 999 (LinkedIn's non-standard block) and
// 503. A Retry-After header is honoured when present.
func (s *Scraper) getWithRetry(target string, extraHeaders map[string]string, attempts int) (string, error) {
	backoff := []time.Duration{5 * time.Second, 20 * time.Second, 45 * time.Second}
	var lastStatus int

	for attempt := 0; attempt < attempts; attempt++ {
		body, _, status, err := s.httpGet(target, extraHeaders)
		if err != nil {
			return "", err
		}
		lastStatus = status

		switch status {
		case http.StatusOK:
			return body, nil
		case http.StatusTooManyRequests, 999, http.StatusServiceUnavailable:
			if attempt == attempts-1 {
				break
			}
			wait := backoff[min(attempt, len(backoff)-1)]
			wait += time.Duration(rand.Intn(3000)) * time.Millisecond //nolint:gosec // jitter only
			log.Printf("HTTP %d from %s — retrying in %s (attempt %d/%d)", status, target, wait.Round(time.Second), attempt+1, attempts)
			time.Sleep(wait)
			continue
		default:
			return "", fmt.Errorf("unexpected HTTP %d", status)
		}
	}

	return "", fmt.Errorf("HTTP %d after %d attempts", lastStatus, attempts)
}

// resolveURL turns a possibly relative href into an absolute URL.
func resolveURL(baseURL, href string) string {
	if href == "" {
		return ""
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return href
	}
	ref, err := url.Parse(href)
	if err != nil {
		return href
	}
	return base.ResolveReference(ref).String()
}

// ---------------------------------------------------------------------------
// Advert freshness
//
// Each board can filter by date at the URL level, which is much cheaper than
// fetching a page and throwing most of it away. The boards only offer fixed
// buckets, so the bucket is always at least as wide as the cutoff, and the
// exact per-advert date (where the board shows one) is checked afterwards.
// ---------------------------------------------------------------------------

// seekDateRanges are the buckets SEEK accepts for daterange; it ignores others.
var seekDateRanges = []int{1, 3, 7, 14, 31}

// indeedFromAges are the buckets Indeed accepts for fromage.
var indeedFromAges = []int{1, 3, 7, 14}

// closestBucket returns the smallest bucket that covers days (or the widest).
func closestBucket(days int, buckets []int) int {
	for _, b := range buckets {
		if days <= b {
			return b
		}
	}
	return buckets[len(buckets)-1]
}

// withDateFilter adds the board's own "posted since" filter to a search URL.
func withDateFilter(rawURL, board string, days int) string {
	if days <= 0 {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	switch board {
	case "seek":
		q.Set("daterange", strconv.Itoa(closestBucket(days, seekDateRanges)))
	case "indeed":
		q.Set("fromage", strconv.Itoa(closestBucket(days, indeedFromAges)))
	case "linkedin":
		// f_TPR is "time posted range" in seconds.
		q.Set("f_TPR", fmt.Sprintf("r%d", days*24*3600))
	default:
		return rawURL
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// relativeAgeRe matches the age labels the boards print under a listing:
// "18m ago", "19h ago", "11d ago", "30d+ ago", "2 weeks ago".
var relativeAgeRe = regexp.MustCompile(`^(\d+)\s*(m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days|w|wk|week|weeks|mo|month|months)\s*\+?\s*ago$`)

// parseRelativeAge turns "11d ago" into a timestamp. Returns nil when the text
// is not an age the board formats this way.
func parseRelativeAge(text string, now time.Time) *time.Time {
	text = strings.ToLower(strings.TrimSpace(text))
	m := relativeAgeRe.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return nil
	}

	var unit time.Duration
	switch m[2] {
	case "m", "min", "mins", "minute", "minutes":
		unit = time.Minute
	case "h", "hr", "hrs", "hour", "hours":
		unit = time.Hour
	case "d", "day", "days":
		unit = 24 * time.Hour
	case "w", "wk", "week", "weeks":
		unit = 7 * 24 * time.Hour
	default: // month(s)
		unit = 30 * 24 * time.Hour
	}

	posted := now.Add(-time.Duration(n) * unit)
	return &posted
}

// parseDateOnly parses the date LinkedIn puts in a <time datetime> attribute.
func parseDateOnly(value string, now time.Time) *time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if t, err := time.ParseInLocation("2006-01-02", value, now.Location()); err == nil {
		return &t
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return &t
	}
	return nil
}

// recentOnly drops listings whose advert is older than the cutoff. Listings the
// board gave no date for are kept: the board's own date filter already narrowed
// the page, and dropping them would silently lose results.
func (s *Scraper) recentOnly(jobs []*database.Job) (kept []*database.Job, dropped int) {
	if s.maxAgeDays <= 0 || len(jobs) == 0 {
		return jobs, 0
	}
	cutoff := time.Duration(s.maxAgeDays) * 24 * time.Hour
	now := time.Now()

	kept = make([]*database.Job, 0, len(jobs))
	for _, job := range jobs {
		if job.PostedAt != nil && now.Sub(*job.PostedAt) > cutoff {
			dropped++
			continue
		}
		kept = append(kept, job)
	}
	return kept, dropped
}

// ---------------------------------------------------------------------------
// SEEK
// ---------------------------------------------------------------------------

// logAgeFilter applies the freshness cutoff and reports what it dropped.
func (s *Scraper) logAgeFilter(jobs []*database.Job, board string) []*database.Job {
	kept, dropped := s.recentOnly(jobs)
	if dropped > 0 {
		log.Printf("%s: dropped %d advert(s) older than %d days", board, dropped, s.maxAgeDays)
	}
	return kept
}

// ScrapeSeek scrapes job listings from SEEK.
//
// SEEK serves its search results as plain HTML, so HTTP is tried first: it is
// faster and lighter than a browser. A 403, a challenge page or an empty parse
// sends the same URL through the browser instead.
func (s *Scraper) ScrapeSeek(searchURL string) ([]*database.Job, error) {
	searchURL = withDateFilter(searchURL, "seek", s.maxAgeDays)
	body, finalURL, status, err := s.httpGet(searchURL, nil)
	if err == nil && status == http.StatusOK && !looksBlocked(body) {
		jobs := parseSeekHTML(body, finalURL)
		if len(jobs) > 0 {
			return s.logAgeFilter(jobs, "SEEK"), nil
		}
		log.Printf("SEEK: HTTP 200 but no job cards parsed from %s", searchURL)
	} else if err != nil {
		log.Printf("SEEK: HTTP fetch failed (%v) — trying the browser", err)
	} else if status != http.StatusOK {
		log.Printf("SEEK: HTTP %d — trying the browser", status)
	} else {
		log.Printf("SEEK: bot challenge on the HTTP path — trying the browser")
	}

	return s.scrapeSeekViaBrowser(searchURL)
}

func (s *Scraper) scrapeSeekViaBrowser(searchURL string) ([]*database.Job, error) {
	if s.fetcher == nil {
		// No browser to fall back on. A readable page with no cards is not a
		// failure the caller can act on, so report it as an empty result.
		log.Printf("SEEK: %s produced no job cards and browser rendering is disabled", searchURL)
		return nil, nil
	}

	page, err := s.fetcher.FetchPage(searchURL, seekWaitSelector)
	if err != nil {
		return nil, fmt.Errorf("browser fetch failed: %w", err)
	}
	if page.Blocked {
		return nil, fmt.Errorf("SEEK kept a bot challenge open (page title %q)", page.Title)
	}

	jobs := parseSeekHTML(page.HTML, page.FinalURL)
	if len(jobs) == 0 {
		// Rendered fine but nothing matched: an empty result set is a fact about
		// the search, not a failed scan, so it is reported as zero rather than
		// counted as a failure.
		log.Printf("SEEK: rendered page %q has no job cards", page.Title)
	}
	return s.logAgeFilter(jobs, "SEEK"), nil
}

// parseSeekHTML extracts jobs from a SEEK search results page.
func parseSeekHTML(html, baseURL string) []*database.Job {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		log.Printf("SEEK: cannot parse HTML: %v", err)
		return nil
	}

	var jobs []*database.Job
	seen := make(map[string]bool) // dedup within a page (promoted vs standard cards)

	doc.Find(seekCardSelector).Each(func(_ int, card *goquery.Selection) {
		title := strings.TrimSpace(card.Find("a[data-testid='job-card-title']").First().Text())
		if title == "" {
			title = strings.TrimSpace(card.Find("a[data-automation='jobTitle']").First().Text())
		}
		if title == "" {
			title = strings.TrimSpace(card.AttrOr("aria-label", ""))
		}

		href, _ := card.Find("a[data-testid='job-list-view-job-link']").First().Attr("href")
		if href == "" {
			href, _ = card.Find("a[data-testid='job-card-title']").First().Attr("href")
		}
		jobURL := resolveURL(baseURL, href)

		company := ""
		card.Find("a").EachWithBreak(func(_ int, a *goquery.Selection) bool {
			h, _ := a.Attr("href")
			text := strings.TrimSpace(a.Text())
			if text != "" && (strings.HasSuffix(h, "-jobs") || strings.Contains(h, "advertiserid=")) {
				company = text
				return false
			}
			return true
		})

		location := ""
		card.Find("a").EachWithBreak(func(_ int, a *goquery.Selection) bool {
			h, _ := a.Attr("href")
			text := strings.TrimSpace(a.Text())
			if text != "" && strings.Contains(h, "/in-") && !strings.Contains(h, "All") {
				location = text
				return false
			}
			return true
		})

		salary := strings.TrimSpace(card.Find("[data-testid='job-salary']").First().Text())
		if salary == "" {
			card.Find("span").EachWithBreak(func(_ int, span *goquery.Selection) bool {
				text := strings.TrimSpace(span.Text())
				if strings.Contains(text, "$") && len(text) < 100 {
					salary = text
					return false
				}
				return true
			})
		}

		// SEEK prints the age under the card, e.g. "19h ago" or "11d ago".
		postedAt := parseRelativeAge(card.Find("[data-automation='jobListingDate']").First().Text(), time.Now())

		if title == "" || jobURL == "" {
			return
		}

		externalID := "seek-" + card.AttrOr("data-job-id", "")
		if card.AttrOr("data-job-id", "") == "" {
			externalID = extractJobID(jobURL)
		}
		if seen[externalID] {
			return
		}
		seen[externalID] = true

		job := &database.Job{
			Source:     "seek",
			URL:        jobURL,
			Title:      title,
			Company:    company,
			Location:   location,
			Salary:     salary,
			Status:     "discovered",
			ExternalID: externalID,
			PostedAt:   postedAt,
		}
		job.JobType = database.DetectJobType(job.Title, job.Salary, job.URL)
		jobs = append(jobs, job)
	})

	return jobs
}

// ---------------------------------------------------------------------------
// LinkedIn (guest API — plain HTTP, no JavaScript required)
// ---------------------------------------------------------------------------

// ScrapeLinkedIn scrapes LinkedIn job listings using LinkedIn's public guest APIs.
//
// Two-step approach (no JavaScript rendering required):
//  1. GET seeMoreJobPostings → HTML with job cards, URLs and IDs
//  2. GET jobs-guest/jobs/api/jobPosting/{id} → HTML with full description
//
// LinkedIn answers bursts with 429/999, so requests are paced and retried; when
// it keeps refusing, the remaining descriptions are skipped rather than failing
// the whole board (the analysis step ignores listings with no description).
func (s *Scraper) ScrapeLinkedIn(searchURL string) ([]*database.Job, error) {
	apiURL := linkedInSearchToAPI(withDateFilter(searchURL, "linkedin", s.maxAgeDays))
	log.Printf("LinkedIn: fetching job list from %s", apiURL)

	jobs, err := s.fetchLinkedInJobList(apiURL)
	if err != nil {
		return nil, err
	}
	log.Printf("LinkedIn: found %d jobs, fetching descriptions...", len(jobs))

	throttled := 0
	for _, job := range jobs {
		jobID := linkedInJobIDFromExternal(job.ExternalID)
		if jobID == "" {
			continue
		}

		desc, err := s.fetchLinkedInDescription(jobID)
		switch {
		case err == nil:
			throttled = 0
			job.Description = desc
			// Throttle description fetches to stay polite.
			time.Sleep(s.delay + time.Duration(rand.Intn(1000))*time.Millisecond) //nolint:gosec // jitter only
		case errors.Is(err, errRateLimited):
			// Descriptions are best-effort: the listing itself is already
			// useful, and the analysis step skips listings with no
			// description. Give LinkedIn a pause, then stop asking if it
			// keeps refusing rather than stalling the whole run.
			throttled++
			log.Printf("LinkedIn: rate limited fetching a description (attempt %d)", throttled)
			if throttled >= 3 {
				log.Printf("LinkedIn: still rate limited — keeping %d listings without descriptions", len(jobs)-throttled)
				return s.logAgeFilter(jobs, "LinkedIn"), nil
			}
			time.Sleep(15 * time.Second)
		default:
			log.Printf("LinkedIn: could not fetch description for %q: %v", job.Title, err)
		}
	}

	return s.logAgeFilter(jobs, "LinkedIn"), nil
}

// fetchLinkedInJobList scrapes the seeMoreJobPostings API for job summaries.
func (s *Scraper) fetchLinkedInJobList(apiURL string) ([]*database.Job, error) {
	body, err := s.getWithRetry(apiURL, map[string]string{
		"Accept": "text/html,application/xhtml+xml,*/*;q=0.8",
	}, 3)
	if err != nil {
		return nil, fmt.Errorf("linkedin: %w", err)
	}

	if looksBlocked(body) {
		return nil, errors.New("linkedin: returned a bot challenge instead of job cards")
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("linkedin: cannot parse HTML: %w", err)
	}

	var jobs []*database.Job
	doc.Find(linkedInCardSelector).Each(func(_ int, card *goquery.Selection) {
		jobURL := ""
		if href, ok := card.Find("a.base-card__full-link").First().Attr("href"); ok {
			jobURL = strings.TrimSpace(href)
			// Strip tracking query params, keep clean URL.
			if u, err := url.Parse(jobURL); err == nil {
				u.RawQuery = ""
				jobURL = u.String()
			}
		}

		jobID := urnToJobID(card.AttrOr("data-entity-urn", ""))

		title := strings.TrimSpace(card.Find("h3.base-search-card__title").First().Text())
		company := strings.TrimSpace(card.Find("h4.base-search-card__subtitle").First().Text())
		if company == "" {
			company = strings.TrimSpace(card.Find("a.hidden-nested-link").First().Text())
		}
		location := strings.TrimSpace(card.Find("span.job-search-card__location").First().Text())
		// LinkedIn puts the posting date in <time class="job-search-card__listdate"
		// datetime="2026-12-04">.
		postedAt := parseDateOnly(card.Find("time[datetime]").First().AttrOr("datetime", ""), time.Now())

		if title == "" || jobID == "" {
			return
		}

		// Normalise job URL: prefer /jobs/view/{id}/ for consistency.
		if jobURL == "" || !strings.Contains(jobURL, "/jobs/view/") {
			jobURL = fmt.Sprintf("https://www.linkedin.com/jobs/view/%s/", jobID)
		}

		job := &database.Job{
			Source:     "linkedin",
			URL:        jobURL,
			Title:      title,
			Company:    company,
			Location:   location,
			Status:     "discovered",
			ExternalID: "linkedin-" + jobID,
			PostedAt:   postedAt,
		}
		job.JobType = database.DetectJobType(job.Title, job.Salary, job.URL)
		jobs = append(jobs, job)
		log.Printf("Found LinkedIn job: %s at %s (id=%s)", job.Title, job.Company, jobID)
	})

	return jobs, nil
}

// errRateLimited marks a request the board refused because of request volume,
// as opposed to one that failed outright.
var errRateLimited = errors.New("rate limited")

// fetchLinkedInDescription fetches the full job description from LinkedIn's
// guest jobPosting API (no JS required).
//
// It makes a single attempt: the caller decides whether a rate limit is worth
// waiting out, because descriptions are optional while the listing is not.
func (s *Scraper) fetchLinkedInDescription(jobID string) (string, error) {
	apiURL := fmt.Sprintf("https://www.linkedin.com/jobs-guest/jobs/api/jobPosting/%s", jobID)

	body, _, status, err := s.httpGet(apiURL, map[string]string{
		"Accept": "text/html,application/xhtml+xml,*/*;q=0.8",
	})
	if err != nil {
		return "", err
	}

	switch status {
	case http.StatusOK:
		// fall through to parsing
	case http.StatusTooManyRequests, 999, http.StatusServiceUnavailable:
		return "", errRateLimited
	default:
		return "", fmt.Errorf("LinkedIn description API returned HTTP %d", status)
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		return "", err
	}

	// The description is inside div.show-more-less-html__markup
	descHTML, _ := doc.Find("div.show-more-less-html__markup").Html()
	return strings.TrimSpace(htmlToText(descHTML)), nil
}

// htmlToText converts simple HTML to plain text by stripping tags and
// converting common block elements to newlines.
func htmlToText(h string) string {
	// Replace block-level tags with newlines
	for _, tag := range []string{"</p>", "<br>", "<br/>", "<br />", "</li>", "</h1>", "</h2>", "</h3>", "</h4>"} {
		h = strings.ReplaceAll(h, tag, tag+"\n")
	}
	// Strip remaining tags
	inTag := false
	var sb strings.Builder
	for _, ch := range h {
		switch {
		case ch == '<':
			inTag = true
		case ch == '>':
			inTag = false
		case !inTag:
			sb.WriteRune(ch)
		}
	}
	// Collapse blank lines
	lines := strings.Split(sb.String(), "\n")
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// linkedInSearchToAPI converts a LinkedIn search page URL to the seeMoreJobPostings
// guest API endpoint, which returns static HTML (no JS required).
//
// e.g. https://www.linkedin.com/jobs/search/?keywords=golang&location=Melbourne
//
//	→ https://www.linkedin.com/jobs-guest/jobs/api/seeMoreJobPostings/search?keywords=golang&location=Melbourne&start=0
func linkedInSearchToAPI(searchURL string) string {
	u, err := url.Parse(searchURL)
	if err != nil {
		return searchURL
	}
	if strings.Contains(u.Path, "jobs-guest") {
		return searchURL // already the API URL
	}

	q := u.Query()
	if q.Get("start") == "" {
		q.Set("start", "0")
	}
	return "https://www.linkedin.com/jobs-guest/jobs/api/seeMoreJobPostings/search?" + q.Encode()
}

// urnToJobID extracts the numeric job ID from a LinkedIn URN.
// e.g. "urn:li:jobPosting:4381775795" → "4381775795"
func urnToJobID(urn string) string {
	parts := strings.Split(urn, ":")
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

// linkedInJobIDFromExternal extracts the raw job ID from an ExternalID like "linkedin-4381775795".
func linkedInJobIDFromExternal(externalID string) string {
	return strings.TrimPrefix(externalID, "linkedin-")
}

// ---------------------------------------------------------------------------
// Indeed
// ---------------------------------------------------------------------------

// ScrapeIndeed scrapes job listings from Indeed.
//
// Indeed's Cloudflare lets a plain HTTP GET through with minimal headers on most
// attempts (it may challenge one), which is far cheaper than a browser. When
// HTTP is refused outright — as it was for a period in December — the browser
// is the fallback, not the other way round: when HTTP works the headless
// browser is the one being challenged.
func (s *Scraper) ScrapeIndeed(searchURL string) ([]*database.Job, error) {
	// Indeed does not print a per-card date, so its own fromage filter is what
	// keeps the page inside the cutoff.
	searchURL = withDateFilter(searchURL, "indeed", s.maxAgeDays)

	// The mobile app's GraphQL API returns listings with their advert text and
	// needs no session, so it is tried before HTML: it is the only route that
	// still yields descriptions, and it also carries the posting date.
	if jobs, err := s.scrapeIndeedGraphQL(searchURL); err == nil {
		if len(jobs) > 0 {
			return s.logAgeFilter(jobs, "Indeed"), nil
		}
		log.Printf("Indeed: GraphQL returned no listings for %s", searchURL)
	} else {
		log.Printf("Indeed: GraphQL failed (%v) — falling back to the HTML search", err)
	}

	// Plain HTTP, a few attempts: the challenge is intermittent.
	var lastErr error
	const httpAttempts = 3
	for attempt := 1; attempt <= httpAttempts; attempt++ {
		body, _, status, err := s.httpGet(searchURL, nil)
		if err == nil && status == http.StatusForbidden {
			// Cloudflare answers Go's TLS fingerprint with a challenge while
			// accepting curl's from the same address; try curl before giving up.
			if cb, _, cs, cerr := curlGet(searchURL); cerr == nil && cs == http.StatusOK {
				log.Printf("Indeed: Go client got HTTP %d, curl got HTTP %d — using curl", status, cs)
				body, status, err = cb, cs, nil
			}
		}
		switch {
		case err != nil:
			lastErr = err
		case status == http.StatusOK && !looksBlocked(body):
			jobs := parseIndeedHTML(body, searchURL)
			if len(jobs) == 0 {
				// Readable page, nothing matched: an empty result set, not a failure.
				log.Printf("Indeed: HTTP page had no job cards (empty result or changed markup)")
			}
			return s.logAgeFilter(jobs, "Indeed"), nil
		default:
			lastErr = fmt.Errorf("HTTP %d", status)
		}

		if attempt < httpAttempts {
			wait := time.Duration(attempt*4) * time.Second
			log.Printf("Indeed: %v — retrying in %s (attempt %d/%d)", lastErr, wait, attempt, httpAttempts)
			time.Sleep(wait)
		}
	}
	log.Printf("Indeed: plain HTTP failed (%v) — trying the browser", lastErr)

	if s.fetcher != nil {
		page, err := s.fetcher.FetchPage(searchURL, indeedWaitSelector)
		switch {
		case err != nil:
			log.Printf("Indeed: browser fetch failed: %v", err)
		case page.Blocked:
			log.Printf("Indeed: browser kept a bot challenge open (title %q)", page.Title)
		default:
			jobs := parseIndeedHTML(page.HTML, searchURL)
			if len(jobs) == 0 {
				log.Printf("Indeed: rendered page %q has no job cards", page.Title)
			}
			return s.logAgeFilter(jobs, "Indeed"), nil
		}
	}

	return nil, fmt.Errorf("indeed: %v, and the browser could not get through either", lastErr)
}

// parseIndeedHTML extracts jobs from an Indeed search results page.
func parseIndeedHTML(html, baseURL string) []*database.Job {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		log.Printf("Indeed: cannot parse HTML: %v", err)
		return nil
	}

	var jobs []*database.Job
	seen := make(map[string]bool)

	doc.Find(indeedCardSelector).Each(func(_ int, card *goquery.Selection) {
		var title, jobKey, href string

		link := card.Find("h3.jobTitle a, h2.jobTitle a, a.jcs-JobTitle, h2 a[data-jk], a[data-jk]").First()
		if link.Length() > 0 {
			title = strings.TrimSpace(link.AttrOr("aria-label", ""))
			title = strings.TrimPrefix(title, "full details of ")
			if title == "" {
				title = strings.TrimSpace(link.Find("span[title]").First().AttrOr("title", ""))
			}
			if title == "" {
				title = strings.TrimSpace(link.Text())
			}
			jobKey, _ = link.Attr("data-jk")
			href, _ = link.Attr("href")
		}
		if title == "" {
			title = strings.TrimSpace(card.Find("h2 span[title], h3 span[title]").First().AttrOr("title", ""))
		}

		company := strings.TrimSpace(card.Find("span.companyName, span[data-testid='company-name']").First().Text())
		location := strings.TrimSpace(card.Find("div.companyLocation, div[data-testid='text-location']").First().Text())
		salary := strings.TrimSpace(card.Find("div.salary-snippet, li.salary-snippet-container, div.metadata.salary-snippet-container").First().Text())
		if salary == "" {
			salary = strings.TrimSpace(card.Find("div[data-testid='attribute_snippet_testid']").First().Text())
		}

		// The canonical job URL is /viewjob?jk=..., which survives the
		// sponsored-click redirects that otherwise end up in the href.
		jobURL := ""
		if jobKey != "" {
			jobURL = "https://au.indeed.com/viewjob?jk=" + jobKey
		} else if href != "" {
			jobURL = resolveURL(baseURL, href)
		}

		if title == "" || jobURL == "" {
			return
		}

		externalID := "indeed-" + jobKey
		if jobKey == "" {
			externalID = extractJobID(jobURL)
		}
		if seen[externalID] {
			return
		}
		seen[externalID] = true

		job := &database.Job{
			Source:     "indeed",
			URL:        jobURL,
			Title:      title,
			Company:    company,
			Location:   location,
			Salary:     salary,
			Status:     "discovered",
			ExternalID: externalID,
		}
		job.JobType = database.DetectJobType(job.Title, job.Salary, job.URL)
		jobs = append(jobs, job)
	})

	return jobs
}

// ---------------------------------------------------------------------------
// Advert text ("descriptions")
//
// A listing without advert text cannot be scored (internal/analyzer skips it),
// so scraping a board without fetching descriptions only fills the database and
// never produces matches. LinkedIn's description travels with its guest API;
// SEEK and Indeed need a separate job-page fetch.
// ---------------------------------------------------------------------------

const (
	seekDescriptionSelector   = "div[data-automation='jobAdDetails']"
	indeedDescriptionSelector = "div.simple-job-description-html"

	// minAdvertChars is the shortest text worth storing as an advert. It matches
	// analyzer.MinDescriptionChars; anything shorter is a stub or a failed fetch.
	minAdvertChars = 200
)

// FetchDescription returns the advert text for one stored listing using the
// cheapest transport that board allows.
func (s *Scraper) FetchDescription(job *database.Job) (string, error) {
	switch job.Source {
	case "seek":
		return s.fetchHTTPSection(job.URL, seekDescriptionSelector)
	case "indeed":
		return s.fetchIndeedDescription(job.URL)
	case "linkedin":
		return s.fetchLinkedInDescription(linkedInJobIDFromExternal(job.ExternalID))
	default:
		return "", fmt.Errorf("no description fetcher for source %q", job.Source)
	}
}

// fetchHTTPSection fetches a page over plain HTTP and returns the text inside
// the first element matching selector.
func (s *Scraper) fetchHTTPSection(pageURL, selector string) (string, error) {
	body, _, status, err := s.httpGet(pageURL, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", status)
	}
	if looksBlocked(body) {
		return "", errors.New("bot challenge instead of the job page")
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		return "", err
	}
	section := doc.Find(selector).First()
	if section.Length() == 0 {
		return "", fmt.Errorf("no %s on the page", selector)
	}
	html, err := section.Html()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(htmlToText(html)), nil
}

// fetchIndeedDescription fetches an Indeed job advert.
//
// The desktop /viewjob path stays behind a Cloudflare challenge even in a real
// browser, while the mobile path (/m/viewjob) renders. Indeed also refuses the
// mobile path to plain HTTP clients, so this needs the browser.
func (s *Scraper) fetchIndeedDescription(jobURL string) (string, error) {
	jk := indeedJobKey(jobURL)
	if jk == "" {
		return "", fmt.Errorf("no jk= in %s", jobURL)
	}
	mobileURL := "https://au.indeed.com/m/viewjob?jk=" + jk

	if s.fetcher != nil {
		page, err := s.fetcher.FetchPage(mobileURL, indeedDescriptionSelector)
		if err != nil {
			return "", err
		}
		if page.Blocked {
			return "", fmt.Errorf("indeed kept a bot challenge open (title %q)", page.Title)
		}
		if desc := extractSelectorText(page.HTML, indeedDescriptionSelector); desc != "" {
			return desc, nil
		}
		return "", errors.New("rendered Indeed page had no advert text")
	}

	return s.fetchHTTPSection(mobileURL, indeedDescriptionSelector)
}

// extractSelectorText parses html and returns the text of the first match.
func extractSelectorText(html, selector string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return ""
	}
	section := doc.Find(selector).First()
	if section.Length() == 0 {
		return ""
	}
	inner, err := section.Html()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(htmlToText(inner))
}

// indeedJobKey pulls the jk= job key out of an Indeed URL.
func indeedJobKey(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if jk := u.Query().Get("jk"); jk != "" {
		return jk
	}
	// Older stored URLs keep the key in the path segment after "?jk=".
	if idx := strings.Index(rawURL, "jk="); idx != -1 {
		jk := rawURL[idx+3:]
		if amp := strings.IndexAny(jk, "&#"); amp != -1 {
			jk = jk[:amp]
		}
		return jk
	}
	return ""
}

// FillMissingDescriptions fetches advert text for stored listings that have
// none, so the analysis step can score them.
//
// It spends a budget rather than running to completion: each listing costs a
// page fetch, and a scan stores far more adverts than one run can cover.
// Leftovers are picked up by the next run, because a listing with no advert
// text is never scored.
//
// Fetches run on several workers because the cost is network latency, not CPU:
// SEEK and LinkedIn are plain HTTP, and Indeed's pages queue on the browser
// service's own pool. Database writes stay on this goroutine — SQLite has a
// single writer.
func (s *Scraper) FillMissingDescriptions(userID uint, limit int) (filled int) {
	if limit <= 0 {
		return 0
	}

	db := database.GetDB()
	var jobs []database.Job
	// Newest first: a scan stores far more adverts than one run can fetch text
	// for, and the freshest ones are the ones worth scoring this week. Older
	// leftovers are picked up by later runs.
	if err := db.Where("user_id = ? AND (description IS NULL OR description = '')", userID).
		Order("id desc").Limit(limit).Find(&jobs).Error; err != nil {
		log.Printf("Description backfill: cannot read listings: %v", err)
		return 0
	}
	if len(jobs) == 0 {
		return 0
	}
	log.Printf("Description backfill: %d listing(s) without advert text, %d worker(s)", len(jobs), descriptionWorkers())

	// Interleave boards so a single board's backlog cannot consume the whole
	// budget. LinkedIn always carries a backlog — every listing whose
	// description was rate-limited stays behind.
	jobs = interleaveBySource(jobs)

	type fetched struct {
		job  *database.Job
		desc string
		err  error
	}

	var (
		mu      sync.Mutex
		fails   = make(map[string]int)
		aborted = make(map[string]bool)
	)
	// stopped reports whether a board has refused too often to keep asking.
	stopped := func(source string) bool {
		mu.Lock()
		defer mu.Unlock()
		return aborted[source]
	}
	record := func(source string, ok bool) {
		mu.Lock()
		defer mu.Unlock()
		if ok {
			fails[source] = 0
			return
		}
		fails[source]++
		if fails[source] >= 3 {
			aborted[source] = true
		}
	}

	work := make(chan *database.Job)
	results := make(chan fetched)

	var wg sync.WaitGroup
	for i := 0; i < descriptionWorkers(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range work {
				// A board that keeps refusing (challenge, blocked path) would
				// otherwise burn the whole budget.
				if stopped(job.Source) {
					continue
				}
				desc, err := s.FetchDescription(job)
				if err == nil && len(desc) < minAdvertChars {
					err = fmt.Errorf("advert text too short (%d chars)", len(desc))
				}
				record(job.Source, err == nil)
				if err != nil {
					results <- fetched{job: job, err: err}
					continue
				}
				results <- fetched{job: job, desc: desc}
				// Politeness, per worker.
				time.Sleep(s.delay/2 + time.Duration(rand.Intn(400))*time.Millisecond) //nolint:gosec // jitter only
			}
		}()
	}

	go func() {
		for i := range jobs {
			work <- &jobs[i]
		}
		close(work)
		wg.Wait()
		close(results)
	}()

	for res := range results {
		if res.err != nil {
			log.Printf("Description backfill: %s %s: %v", res.job.Source, res.job.Title, res.err)
			continue
		}
		if err := db.Model(res.job).Update("description", res.desc).Error; err != nil {
			log.Printf("Description backfill: cannot save %s: %v", res.job.Title, err)
			continue
		}
		filled++
		fmt.Printf("  Fetched advert text: %s at %s (%d chars)\n", res.job.Title, res.job.Company, len(res.desc))
	}

	return filled
}

// descriptionWorkers is how many advert fetches run at once
// (SCAN_DESCRIPTION_WORKERS, default 4, clamped to 1..8).
func descriptionWorkers() int {
	const def = 4
	raw := strings.TrimSpace(os.Getenv("SCAN_DESCRIPTION_WORKERS"))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return def
	}
	if n > 8 {
		return 8
	}
	return n
}

// interleaveBySource reorders jobs so that boards take turns: first listing of
// each board, then the second of each, and so on. Order within a board is kept.
func interleaveBySource(jobs []database.Job) []database.Job {
	perSource := make(map[string][]database.Job)
	var order []string
	for _, job := range jobs {
		if _, seen := perSource[job.Source]; !seen {
			order = append(order, job.Source)
		}
		perSource[job.Source] = append(perSource[job.Source], job)
	}

	out := make([]database.Job, 0, len(jobs))
	for {
		progressed := false
		for _, source := range order {
			if len(perSource[source]) == 0 {
				continue
			}
			out = append(out, perSource[source][0])
			perSource[source] = perSource[source][1:]
			progressed = true
		}
		if !progressed {
			break
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Persistence and helpers
// ---------------------------------------------------------------------------

// SaveJobs saves scraped jobs to the database, skipping existing ones.
func SaveJobs(jobs []*database.Job, userID uint) error {
	db := database.GetDB()

	for _, job := range jobs {
		job.UserID = userID

		var existing database.Job
		result := db.Where("external_id = ? AND user_id = ?", job.ExternalID, userID).First(&existing)
		if result.Error == nil {
			log.Printf("Job already exists: %s", job.Title)
			continue
		}
		if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
			log.Printf("Database error checking job %s: %v", job.Title, result.Error)
			continue
		}

		if err := db.Create(job).Error; err != nil {
			log.Printf("Failed to save job %s: %v", job.Title, err)
			continue
		}
		log.Printf("Saved new job: %s", job.Title)
	}

	return nil
}

// extractJobID extracts a unique job ID from a job board URL.
func extractJobID(rawURL string) string {
	parts := strings.Split(rawURL, "/")

	if strings.Contains(rawURL, "indeed.com") {
		if idx := strings.Index(rawURL, "jk="); idx != -1 {
			jk := rawURL[idx+3:]
			if amp := strings.Index(jk, "&"); amp != -1 {
				jk = jk[:amp]
			}
			return "indeed-" + jk
		}
		return "indeed-" + rawURL
	}

	if strings.Contains(rawURL, "linkedin.com") {
		for i, part := range parts {
			if part == "view" && i+1 < len(parts) {
				id := strings.Split(parts[i+1], "?")[0]
				// Strip slug text, keep only the trailing numeric ID
				// e.g. "graduate-software-engineer-at-blackmagic-design-4381775795" → "4381775795"
				if dash := strings.LastIndex(id, "-"); dash != -1 {
					if numeric := id[dash+1:]; isNumeric(numeric) {
						return "linkedin-" + numeric
					}
				}
				return "linkedin-" + id
			}
		}
		return "linkedin-" + rawURL
	}

	if strings.Contains(rawURL, "seek.com") {
		for i, part := range parts {
			if part == "job" && i+1 < len(parts) {
				// Strip query parameters so the same job isn't stored
				// under two different IDs (e.g. type=promoted vs type=standard)
				jobID := strings.Split(parts[i+1], "?")[0]
				return "seek-" + jobID
			}
		}
		return "seek-" + rawURL
	}

	return rawURL
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
