package scraper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/guidebee/jobseeker/internal/database"
)

// Indeed's mobile app talks to a GraphQL endpoint that is not behind the HTML
// page's Cloudflare challenge and needs no session: the app headers below are
// enough. Its jobSearch query returns each listing together with the full
// advert text (description.html) — the one thing the HTML job page no longer
// gives an anonymous client.
const indeedGraphQLURL = "https://apis.indeed.com/graphql"

const (
	indeedGraphQLAPIKey  = "161092c2017b5bbab13edb12461a62d5a833871e7cad6d9d475304573de67ac8"
	indeedGraphQLAppUA   = "Mozilla/5.0 (iPhone; CPU iPhone OS 16_6_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Indeed App 193.1"
	indeedGraphQLAppInfo = "appv=193.1; appid=com.indeed.jobsearch; osv=16.6.1; os=ios; dtype=phone"
)

type indeedGQLSalaryRange struct {
	Min *float64 `json:"min"`
	Max *float64 `json:"max"`
}

type indeedGQLJob struct {
	Key           string `json:"key"`
	Title         string `json:"title"`
	DatePublished *int64 `json:"datePublished"`
	DateOnIndeed  *int64 `json:"dateOnIndeed"`
	Description   struct {
		HTML string `json:"html"`
	} `json:"description"`
	Location struct {
		Formatted struct {
			Short string `json:"short"`
			Long  string `json:"long"`
		} `json:"formatted"`
	} `json:"location"`
	Employer *struct {
		Name string `json:"name"`
	} `json:"employer"`
	Attributes []struct {
		Label string `json:"label"`
	} `json:"attributes"`
	Compensation struct {
		CurrencyCode string `json:"currencyCode"`
		BaseSalary   *struct {
			UnitOfWork string               `json:"unitOfWork"`
			Range      indeedGQLSalaryRange `json:"range"`
		} `json:"baseSalary"`
	} `json:"compensation"`
}

type indeedGQLResponse struct {
	Data struct {
		JobSearch struct {
			PageInfo struct {
				NextCursor *string `json:"nextCursor"`
			} `json:"pageInfo"`
			Results []struct {
				Job indeedGQLJob `json:"job"`
			} `json:"results"`
		} `json:"jobSearch"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// buildIndeedGraphQLQuery fills the jobSearch query. Values are interpolated as
// JSON literals, the same way the mobile app builds it.
//
// hours > 0 adds Indeed's own date filter (dateOnIndeed within the last N
// hours). It matters: sorted by relevance, a page of 30 is mostly older ads, so
// without it the freshness cutoff would throw almost everything away.
func buildIndeedGraphQLQuery(what, where string, limit, hours int) string {
	whatLit, _ := json.Marshal(what)
	loc := ""
	if strings.TrimSpace(where) != "" {
		whereLit, _ := json.Marshal(where)
		loc = fmt.Sprintf("location: {where: %s, radius: 50, radiusUnit: MILES}", whereLit)
	}
	filters := ""
	if hours > 0 {
		filters = fmt.Sprintf(`filters: { date: { field: "dateOnIndeed", start: "%dh" } }`, hours)
	}
	return fmt.Sprintf(`query GetJobData {
  jobSearch(what: %s %s limit: %d sort: RELEVANCE %s) {
    pageInfo { nextCursor }
    results {
      job {
        key
        title
        datePublished
        dateOnIndeed
        description { html }
        location { formatted { short long } }
        employer { name }
        attributes { key label }
        compensation { currencyCode baseSalary { unitOfWork range { ... on Range { min max } } } }
      }
    }
  }
}`, whatLit, loc, limit, filters)
}

// formatIndeedGraphQLSalary renders the pay range the way the card does.
func formatIndeedGraphQLSalary(j indeedGQLJob) string {
	if j.Compensation.BaseSalary == nil || j.Compensation.BaseSalary.Range.Min == nil {
		return ""
	}
	unit := map[string]string{
		"YEAR": "a year", "MONTH": "a month", "WEEK": "a week", "DAY": "a day", "HOUR": "an hour",
	}[j.Compensation.BaseSalary.UnitOfWork]
	cur := j.Compensation.CurrencyCode
	sym := ""
	switch cur {
	case "AUD", "USD", "NZD", "CAD", "SGD":
		sym = "$"
	}
	lo := *j.Compensation.BaseSalary.Range.Min
	if j.Compensation.BaseSalary.Range.Max != nil && *j.Compensation.BaseSalary.Range.Max > lo {
		return fmt.Sprintf("%s%.0f - %s%.0f %s", sym, lo, sym, *j.Compensation.BaseSalary.Range.Max, unit)
	}
	return fmt.Sprintf("%s%.0f %s", sym, lo, unit)
}

// scrapeIndeedGraphQL asks Indeed's mobile GraphQL API for a search URL's
// results, with advert text included.
func (s *Scraper) scrapeIndeedGraphQL(searchURL string) ([]*database.Job, error) {
	u, err := url.Parse(searchURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	what := strings.TrimSpace(q.Get("q"))
	where := strings.TrimSpace(q.Get("l"))
	if what == "" {
		return nil, errors.New("indeed: search URL has no q= keyword")
	}

	hours := 0
	if s.maxAgeDays > 0 {
		hours = s.maxAgeDays * 24
	}
	jobs, err := s.indeedGraphQLSearch(what, where, 30, hours)
	if err == nil {
		log.Printf("Indeed: GraphQL returned %d listing(s) for %q", len(jobs), what)
	}
	return jobs, err
}

// indeedGraphQLSearch runs one jobSearch query. hours > 0 asks Indeed for ads
// dated within that window.
func (s *Scraper) indeedGraphQLSearch(what, where string, limit, hours int) ([]*database.Job, error) {
	payload, err := json.Marshal(map[string]string{
		"query": buildIndeedGraphQLQuery(what, where, limit, hours),
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodPost, indeedGraphQLURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("indeed-api-key", indeedGraphQLAPIKey)
	req.Header.Set("accept", "application/json")
	req.Header.Set("indeed-locale", "en-AU")
	req.Header.Set("accept-language", "en-AU,en;q=0.9")
	req.Header.Set("indeed-co", "AU")
	req.Header.Set("user-agent", indeedGraphQLAppUA)
	req.Header.Set("indeed-app-info", indeedGraphQLAppInfo)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return nil, fmt.Errorf("indeed graphql HTTP %d: %s", resp.StatusCode, snippet)
	}

	var parsed indeedGQLResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("indeed graphql: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return nil, fmt.Errorf("indeed graphql: %s", parsed.Errors[0].Message)
	}

	var jobs []*database.Job
	for _, r := range parsed.Data.JobSearch.Results {
		j := r.Job
		if j.Key == "" || j.Title == "" {
			continue
		}

		job := &database.Job{
			Source:      "indeed",
			URL:         "https://au.indeed.com/viewjob?jk=" + j.Key,
			Title:       strings.TrimSpace(j.Title),
			Company:     "",
			Location:    strings.TrimSpace(j.Location.Formatted.Long),
			Salary:      formatIndeedGraphQLSalary(j),
			Description: strings.TrimSpace(htmlToText(j.Description.HTML)),
			Status:      "discovered",
			ExternalID:  "indeed-" + j.Key,
		}
		if job.Location == "" {
			job.Location = strings.TrimSpace(j.Location.Formatted.Short)
		}
		if j.Employer != nil {
			job.Company = strings.TrimSpace(j.Employer.Name)
		}
		if j.DatePublished != nil && *j.DatePublished > 0 {
			posted := time.UnixMilli(*j.DatePublished)
			job.PostedAt = &posted
		}
		job.JobType = database.DetectJobType(job.Title, job.Salary, job.URL)
		jobs = append(jobs, job)
	}

	return jobs, nil
}

// indeedDescriptionViaSearch fetches advert text for an already-stored listing.
//
// The HTML job page is behind a login gate, so there is no per-job endpoint to
// call. Instead the GraphQL jobSearch is asked for the listing's title (and its
// location) and the result with the same job key is used. The lookup is done
// without a date filter: a stored listing may already be past the cutoff.
func (s *Scraper) indeedDescriptionViaSearch(job *database.Job) (string, error) {
	key := strings.TrimPrefix(job.ExternalID, "indeed-")
	if key == job.ExternalID || key == "" {
		key = indeedJobKey(job.URL)
	}
	if key == "" {
		return "", errors.New("indeed: no job key")
	}

	where := strings.TrimSpace(job.Location)
	where = strings.TrimPrefix(where, "Remote in ")

	limit := 30
	if where == "" {
		limit = 50 // no location to narrow it with; widen the net
	}
	results, err := s.indeedGraphQLSearch(job.Title, where, limit, 0)
	if err != nil {
		return "", err
	}
	for _, r := range results {
		if r.ExternalID == "indeed-"+key && r.Description != "" {
			return r.Description, nil
		}
	}

	// Retry once without the location: it is the field most likely to be stale
	// or spelled differently.
	if where != "" {
		if results, err := s.indeedGraphQLSearch(job.Title, "", 50, 0); err == nil {
			for _, r := range results {
				if r.ExternalID == "indeed-"+key && r.Description != "" {
					return r.Description, nil
				}
			}
		}
	}
	return "", fmt.Errorf("indeed: listing %s not found in a title search", key)
}
