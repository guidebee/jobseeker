package scraper

import "testing"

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
