package scraper

import (
	"net/url"
	"testing"
	"time"

	"github.com/guidebee/jobseeker/internal/database"
)

// These tests cover the transport-independent parsing: the same HTML is fed to
// the parser whichever way it was fetched (plain HTTP or rendered browser), so
// fixtures are enough and no network access is needed.

func TestParseSeekHTML(t *testing.T) {
	// Shape taken from a real au.seek.com search page (SEEK 2026 markup).
	const html = `
<html><head><title>ai engineer jobs</title></head><body>
<article data-automation="normalJob" data-testid="job-card" data-job-id="96343146" id="jobcard-1" aria-label="AI Trainer: Coding">
  <a href="/job/96343146?type=standard&amp;ref=search-standalone" data-testid="job-list-view-job-link"></a>
  <div>Listed nineteen hours ago</div>
  <a href="/job/96343146" data-testid="job-card-title">AI Trainer: Coding</a>
  <a href="/DataAnnotation-jobs?advertiserid=123">DataAnnotation</a>
  <a href="/ai-engineer-jobs/in-Melbourne-VIC">Melbourne VIC</a>
  <span data-testid="job-salary">$120k - $140k</span>
  <div data-automation="jobListingDate"><span>2d ago</span></div>
</article>
</body></html>`

	jobs := parseSeekHTML(html, "https://au.seek.com/ai-engineer-jobs")
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}

	job := jobs[0]
	if job.Title != "AI Trainer: Coding" {
		t.Errorf("title = %q", job.Title)
	}
	if job.Company != "DataAnnotation" {
		t.Errorf("company = %q", job.Company)
	}
	if job.Location != "Melbourne VIC" {
		t.Errorf("location = %q", job.Location)
	}
	if job.Salary != "$120k - $140k" {
		t.Errorf("salary = %q", job.Salary)
	}
	if want := "https://au.seek.com/job/96343146?type=standard&ref=search-standalone"; job.URL != want {
		t.Errorf("url = %q, want %q", job.URL, want)
	}
	if job.ExternalID != "seek-96343146" {
		t.Errorf("external id = %q", job.ExternalID)
	}
	if job.Source != "seek" {
		t.Errorf("source = %q", job.Source)
	}
	if job.PostedAt == nil {
		t.Fatal("PostedAt was not parsed from \"2d ago\"")
	}
	if age := time.Since(*job.PostedAt); age < 47*time.Hour || age > 49*time.Hour {
		t.Errorf("PostedAt is %v old, want about 48h", age.Round(time.Minute))
	}
}

func TestParseSeekHTMLDeduplicatesPromotedCard(t *testing.T) {
	// SEEK renders the same ad twice (promoted + standard); both carry the same
	// data-job-id, and only one listing should be stored.
	const html = `
<html><body>
<article data-testid="job-card" data-job-id="111">
  <a data-testid="job-list-view-job-link" href="/job/111?type=promoted"></a>
  <a data-testid="job-card-title">Engineer</a>
</article>
<article data-testid="job-card" data-job-id="111">
  <a data-testid="job-list-view-job-link" href="/job/111?type=standard"></a>
  <a data-testid="job-card-title">Engineer</a>
</article>
</body></html>`

	jobs := parseSeekHTML(html, "https://au.seek.com/x-jobs")
	if len(jobs) != 1 {
		t.Fatalf("expected duplicates to collapse to 1 job, got %d", len(jobs))
	}
	if jobs[0].ExternalID != "seek-111" {
		t.Errorf("external id = %q", jobs[0].ExternalID)
	}
}

func TestParseSeekHTMLSkipsCardWithoutTitle(t *testing.T) {
	const html = `<html><body>
<article data-testid="job-card" data-job-id="222"><a data-testid="job-list-view-job-link" href="/job/222"></a></article>
</body></html>`

	if jobs := parseSeekHTML(html, "https://au.seek.com/x-jobs"); len(jobs) != 0 {
		t.Fatalf("expected no jobs for a card without a title, got %d", len(jobs))
	}
}

func TestParseIndeedHTML(t *testing.T) {
	// Shape taken from a real au.indeed.com search page (Indeed 2026 markup):
	// the title lives in an <h3> whose anchor carries data-jk, and the href is
	// a sponsored /pagead/clk redirect that must not become the stored URL.
	const html = `
<html><body>
<li>
<div class="job_seen_beacon"><table><tbody><tr><td class="resultContent">
  <div><h3 class="jobTitle"><a id="sj_e619" data-jk="e619867f3e6673ec" class="jcs-JobTitle"
      href="/pagead/clk?mo=r&amp;ad=abc" aria-label="full details of Application Engineer - AI Trainer">
      <span title="Application Engineer - AI Trainer" id="jobTitle-e619">Application Engineer - AI Trainer</span></a></h3></div>
  <div class="company_location">
    <span data-testid="company-name">DataAnnotation</span>
    <div data-testid="text-location">Remote in Melbourne VIC</div>
  </div>
  <ul class="metadataContainer"><li class="salary-snippet-container"><div>$1,000 a day</div></li></ul>
</td></tr></tbody></table></div>
</li>
</body></html>`

	jobs := parseIndeedHTML(html, "https://au.indeed.com/jobs?q=ai+engineer")
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}

	job := jobs[0]
	if job.Title != "Application Engineer - AI Trainer" {
		t.Errorf("title = %q", job.Title)
	}
	if job.Company != "DataAnnotation" {
		t.Errorf("company = %q", job.Company)
	}
	if job.Location != "Remote in Melbourne VIC" {
		t.Errorf("location = %q", job.Location)
	}
	if job.Salary != "$1,000 a day" {
		t.Errorf("salary = %q", job.Salary)
	}
	if want := "https://au.indeed.com/viewjob?jk=e619867f3e6673ec"; job.URL != want {
		t.Errorf("url = %q, want %q", job.URL, want)
	}
	if job.ExternalID != "indeed-e619867f3e6673ec" {
		t.Errorf("external id = %q", job.ExternalID)
	}
	if job.Source != "indeed" {
		t.Errorf("source = %q", job.Source)
	}
}

func TestLooksBlocked(t *testing.T) {
	tests := []struct {
		name string
		html string
		want bool
	}{
		{
			name: "cloudflare interstitial",
			html: `<html><head><title>Just a moment...</title></head><body><div id="cf-box-container"></div></body></html>`,
			want: true,
		},
		{
			name: "indeed security check",
			html: `<html><head><title>Security Check - Indeed.com</title></head><body>Enable JavaScript and cookies to continue</body></html>`,
			want: true,
		},
		{
			name: "normal indeed page still loads cloudflare's jsd script",
			html: `<html><head><title>Ai Engineer Jobs | Indeed</title>
				<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script></head>
				<body><div class="job_seen_beacon"></div></body></html>`,
			want: false,
		},
		{
			name: "normal seek page",
			html: `<html><head><title>ai engineer jobs</title></head><body><article data-testid="job-card"></article></body></html>`,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := looksBlocked(tt.html); got != tt.want {
				t.Errorf("looksBlocked() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLinkedInSearchToAPI(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "search page becomes guest api",
			in:   "https://www.linkedin.com/jobs/search/?keywords=go&location=Melbourne",
			want: "https://www.linkedin.com/jobs-guest/jobs/api/seeMoreJobPostings/search?keywords=go&location=Melbourne&start=0",
		},
		{
			name: "existing api url is left alone",
			in:   "https://www.linkedin.com/jobs-guest/jobs/api/seeMoreJobPostings/search?keywords=go&start=25",
			want: "https://www.linkedin.com/jobs-guest/jobs/api/seeMoreJobPostings/search?keywords=go&start=25",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := linkedInSearchToAPI(tt.in); got != tt.want {
				t.Errorf("linkedInSearchToAPI() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractJobID(t *testing.T) {
	tests := []struct {
		url  string
		want string
	}{
		{"https://au.seek.com/job/96343146?type=standard", "seek-96343146"},
		{"https://au.indeed.com/viewjob?jk=abc123&from=serp", "indeed-abc123"},
		{"https://www.linkedin.com/jobs/view/graduate-engineer-at-acme-4381775795/", "linkedin-4381775795"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := extractJobID(tt.url); got != tt.want {
				t.Errorf("extractJobID(%q) = %q, want %q", tt.url, got, tt.want)
			}
		})
	}
}

func TestParseRelativeAge(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		text string
		want time.Duration
		ok   bool
	}{
		{"18m ago", 18 * time.Minute, true},
		{"19h ago", 19 * time.Hour, true},
		{"11d ago", 11 * 24 * time.Hour, true},
		{"30d+ ago", 30 * 24 * time.Hour, true},
		{"2 weeks ago", 14 * 24 * time.Hour, true},
		{"1 month ago", 30 * 24 * time.Hour, true},
		{"Just posted", 0, false},
		{"", 0, false},
		{"Listed 3 days ago", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			got := parseRelativeAge(tt.text, now)
			if !tt.ok {
				if got != nil {
					t.Fatalf("expected no timestamp, got %v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("expected a timestamp")
			}
			if age := now.Sub(*got); age != tt.want {
				t.Errorf("age = %v, want %v", age, tt.want)
			}
		})
	}
}

func TestParseDateOnly(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	got := parseDateOnly("2026-12-04", now)
	if got == nil {
		t.Fatal("expected a timestamp")
	}
	if got.Day() != 4 || got.Month() != time.December {
		t.Errorf("got %v, want 2026-12-04", got)
	}
	if parseDateOnly("", now) != nil {
		t.Error("empty value should give nil")
	}
	if parseDateOnly("not a date", now) != nil {
		t.Error("garbage should give nil")
	}
}

func TestWithDateFilter(t *testing.T) {
	// The cutoff must be covered by the board's own bucket, which is wider when
	// the requested window sits between two buckets.
	tests := []struct {
		name  string
		board string
		url   string
		days  int
		want  map[string]string
	}{
		{
			name:  "seek uses daterange",
			board: "seek",
			url:   "https://www.seek.com.au/jobs?keywords=go",
			days:  14,
			want:  map[string]string{"daterange": "14", "keywords": "go"},
		},
		{
			name:  "seek rounds up to the next bucket",
			board: "seek",
			url:   "https://www.seek.com.au/jobs?keywords=go",
			days:  10,
			want:  map[string]string{"daterange": "14"},
		},
		{
			name:  "indeed uses fromage and keeps existing params",
			board: "indeed",
			url:   "https://au.indeed.com/jobs?q=go&sc=0kf%3Aattr%28DSQF7%29%3B",
			days:  7,
			want:  map[string]string{"fromage": "7", "q": "go"},
		},
		{
			name:  "indeed caps at its widest bucket",
			board: "indeed",
			url:   "https://au.indeed.com/jobs?q=go",
			days:  30,
			want:  map[string]string{"fromage": "14"},
		},
		{
			name:  "linkedin uses f_TPR in seconds",
			board: "linkedin",
			url:   "https://www.linkedin.com/jobs/search/?keywords=go&f_WT=2",
			days:  14,
			want:  map[string]string{"f_TPR": "r1209600", "f_WT": "2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := url.Parse(withDateFilter(tt.url, tt.board, tt.days))
			if err != nil {
				t.Fatalf("result is not a URL: %v", err)
			}
			for k, want := range tt.want {
				if have := got.Query().Get(k); have != want {
					t.Errorf("%s = %q, want %q", k, have, want)
				}
			}
		})
	}
}

func TestWithDateFilterDisabledKeepsURL(t *testing.T) {
	const in = "https://www.seek.com.au/jobs?keywords=go"
	if out := withDateFilter(in, "seek", 0); out != in {
		t.Errorf("days=0 should leave the URL alone, got %q", out)
	}
}

func TestRecentOnlyDropsStaleAds(t *testing.T) {
	s := &Scraper{maxAgeDays: 14}
	old := time.Now().Add(-20 * 24 * time.Hour)
	fresh := time.Now().Add(-2 * 24 * time.Hour)

	jobs := []*database.Job{
		{ExternalID: "too-old", PostedAt: &old},
		{ExternalID: "fresh", PostedAt: &fresh},
		{ExternalID: "no-date"},
	}

	kept, dropped := s.recentOnly(jobs)
	if dropped != 1 {
		t.Errorf("dropped = %d, want 1", dropped)
	}
	if len(kept) != 2 {
		t.Fatalf("kept = %d, want 2", len(kept))
	}
	for _, job := range kept {
		if job.ExternalID == "too-old" {
			t.Error("the 20-day-old advert was kept")
		}
	}
}
