package main

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/guidebee/jobseeker/internal/database"
	"github.com/guidebee/jobseeker/internal/profile"
	"github.com/guidebee/jobseeker/internal/resume"
	"github.com/guidebee/jobseeker/internal/scraper"
	"github.com/guidebee/jobseeker/pkg/claude"
	"github.com/guidebee/jobseeker/pkg/puppeteer"
	"github.com/spf13/cobra"
)

var scanCmd = &cobra.Command{
	Use:   "scan",
	Short: "Scan job boards for new opportunities",
	Long:  `Scrapes configured job boards (SEEK, LinkedIn, Indeed) and saves jobs to the database.`,
	Run:   runScan,
}

var (
	// scanBoard narrows the scan to one board; useful for debugging a single
	// board without waiting for all of them.
	scanBoard string
	// scanLimit caps how many search URLs are used per board (0 = all).
	scanLimit int
)

// boardStat is the per-board tally printed at the end of a scan.
type boardStat struct {
	name     string
	jobs     int
	failures int
}

func runScan(cmd *cobra.Command, args []string) {
	// Initialize app (database and profile)
	prof, err := initApp()
	if err != nil {
		log.Fatalf("Initialization failed: %v", err)
	}

	// Get current user
	user, err := database.GetCurrentUser()
	if err != nil {
		log.Fatalf("Failed to get current user: %v\nRun 'jobseeker init' first", err)
	}
	fmt.Printf("Scanning for user: %s (%s)\n", user.Name, user.Email)

	// Get scraper settings from environment
	delayMs, _ := strconv.Atoi(getEnv("SCRAPER_DELAY_MS", "2000"))

	// Create scraper
	s := scraper.NewScraper(delayMs)

	// Browser rendering. Indeed answers plain HTTP with a Cloudflare challenge
	// on every search URL, so it needs a real browser; SEEK falls back to one
	// when its HTTP path is blocked.
	if svcURL := os.Getenv("PUPPETEER_SERVICE_URL"); svcURL != "" && getEnv("BROWSER_SCAN_ENABLED", "true") != "false" {
		client := puppeteer.NewClient(svcURL)
		if err := client.Ping(); err != nil {
			log.Printf("Browser rendering unavailable (%v) — Indeed will fail and SEEK will use HTTP only", err)
			log.Printf("Start it with: cd puppeteer-service && npm start")
		} else {
			s.UseBrowserFetcher(browserFetcher{client})
			fmt.Printf("Browser rendering: %s\n", svcURL)
		}
	} else if prof.JobBoards["indeed"].Enabled {
		log.Println("PUPPETEER_SERVICE_URL is not set — Indeed will likely be blocked (it needs a browser)")
	}

	fmt.Println("Starting job scan...")
	if days := s.MaxAgeDays(); days > 0 {
		fmt.Printf("Keeping adverts up to %d day(s) old (MAX_JOB_AGE_DAYS)\n", days)
	}

	var stats []boardStat
	totalJobs := 0

	// SEEK
	if boardWanted("seek") && prof.JobBoards["seek"].Enabled {
		fmt.Println("\nScanning SEEK...")
		st := boardStat{name: "SEEK"}

		// Get static URLs from config
		staticURLs := prof.JobBoards["seek"].SearchURLs

		// Try to generate dynamic URLs from resume
		dynamicURLs := generateDynamicURLs(prof)

		// Merge URLs
		allURLs := limitURLs(resume.MergeSearchURLs(dynamicURLs, staticURLs))

		if len(allURLs) == 0 {
			log.Println("No search URLs configured or generated")
		} else {
			fmt.Printf("Total search URLs: %d", len(allURLs))
			if len(staticURLs) > 0 {
				fmt.Printf(" (%d from config", len(staticURLs))
			}
			if len(dynamicURLs) > 0 {
				fmt.Printf(" + %d from resume", len(dynamicURLs))
			}
			fmt.Println(")")

			for i, seekURL := range allURLs {
				fmt.Printf("\n[%d/%d] Scanning: %s\n", i+1, len(allURLs), seekURL)
				jobs, err := s.ScrapeSeek(seekURL)
				if err != nil {
					log.Printf("Error scraping SEEK: %v", err)
					st.failures++
					continue
				}

				fmt.Printf("  Found %d jobs\n", len(jobs))
				if err := scraper.SaveJobs(jobs, user.ID); err != nil {
					log.Printf("  Error saving jobs: %v", err)
				}
				st.jobs += len(jobs)
				totalJobs += len(jobs)
			}
		}
		stats = append(stats, st)
	}

	// LinkedIn
	if boardWanted("linkedin") && prof.JobBoards["linkedin"].Enabled && getEnv("LINKEDIN_SCAN_ENABLED", "true") != "false" {
		fmt.Println("\nScanning LinkedIn...")
		st := boardStat{name: "LinkedIn"}

		linkedinURLs := limitURLs(prof.JobBoards["linkedin"].SearchURLs)

		if len(linkedinURLs) == 0 {
			log.Println("No LinkedIn search URLs configured")
		} else {
			fmt.Printf("Configured %d search URLs\n", len(linkedinURLs))

			for i, linkedinURL := range linkedinURLs {
				fmt.Printf("\n[%d/%d] Scanning: %s\n", i+1, len(linkedinURLs), linkedinURL)
				jobs, err := s.ScrapeLinkedIn(linkedinURL)
				if err != nil {
					log.Printf("Error scraping LinkedIn: %v", err)
					st.failures++
					continue
				}

				fmt.Printf("  Found %d jobs\n", len(jobs))
				if err := scraper.SaveJobs(jobs, user.ID); err != nil {
					log.Printf("  Error saving jobs: %v", err)
				}
				st.jobs += len(jobs)
				totalJobs += len(jobs)
			}
		}
		stats = append(stats, st)
	}

	// Indeed
	if boardWanted("indeed") && prof.JobBoards["indeed"].Enabled {
		fmt.Println("\nScanning Indeed...")
		st := boardStat{name: "Indeed"}

		indeedURLs := limitURLs(prof.JobBoards["indeed"].SearchURLs)

		if len(indeedURLs) == 0 {
			log.Println("No Indeed search URLs configured")
		} else {
			fmt.Printf("Configured %d search URLs\n", len(indeedURLs))

			for i, indeedURL := range indeedURLs {
				fmt.Printf("\n[%d/%d] Scanning: %s\n", i+1, len(indeedURLs), indeedURL)
				jobs, err := s.ScrapeIndeed(indeedURL)
				if err != nil {
					log.Printf("Error scraping Indeed: %v", err)
					st.failures++
					continue
				}

				fmt.Printf("  Found %d jobs\n", len(jobs))
				if err := scraper.SaveJobs(jobs, user.ID); err != nil {
					log.Printf("  Error saving jobs: %v", err)
				}
				st.jobs += len(jobs)
				totalJobs += len(jobs)
			}
		}
		stats = append(stats, st)
	}

	fmt.Printf("\n✓ Scan complete! Found %d total jobs\n", totalJobs)
	printScanSummary(stats)

	// Fetch advert text for listings that have none. Analysis needs the advert,
	// not just the title, so without this step SEEK and Indeed listings could
	// be stored but never scored.
	if limit := descriptionBackfillLimit(); limit > 0 {
		fmt.Printf("\nFetching advert text for up to %d listing(s)...\n", limit)
		filled := s.FillMissingDescriptions(user.ID, limit)
		fmt.Printf("  Filled %d description(s); any remainder is picked up on the next run\n", filled)
	}

	fmt.Println("Run 'jobseeker analyze' to evaluate new jobs with AI")
}

// descriptionBackfillLimit is how many listings get their advert text fetched
// per scan (SCAN_DESCRIPTION_LIMIT, default 100; 0 disables the step).
func descriptionBackfillLimit() int {
	n, err := strconv.Atoi(getEnv("SCAN_DESCRIPTION_LIMIT", "100"))
	if err != nil || n < 0 {
		return 100
	}
	return n
}

// printScanSummary prints the per-board tally: how many listings each board
// returned and how many search URLs failed.
func printScanSummary(stats []boardStat) {
	if len(stats) == 0 {
		return
	}
	fmt.Println()
	fmt.Printf("%-10s %6s %10s\n", "Board", "Jobs", "Failures")
	fmt.Printf("%-10s %6s %10s\n", "-----", "----", "--------")
	for _, st := range stats {
		fmt.Printf("%-10s %6d %10d\n", st.name, st.jobs, st.failures)
	}
}

// browserFetcher adapts the puppeteer service client to scraper.PageFetcher, so
// internal/scraper does not depend on the service client package.
type browserFetcher struct{ c *puppeteer.Client }

func (b browserFetcher) FetchPage(u, sel string) (*scraper.RenderedPage, error) {
	page, err := b.c.FetchPage(u, sel)
	if err != nil {
		return nil, err
	}
	return &scraper.RenderedPage{
		HTML:     page.HTML,
		Title:    page.Title,
		FinalURL: page.FinalURL,
		Blocked:  page.Blocked,
	}, nil
}

// generateDynamicURLs creates search URLs from resume content
func generateDynamicURLs(prof *profile.Profile) []string {
	// Try to load resumes
	resumesDir := "./resumes"
	resumes, err := resume.LoadResumes(resumesDir)
	if err != nil || len(resumes) == 0 {
		// No resumes found, return empty
		return []string{}
	}

	fmt.Printf("✓ Found %d resume(s), generating search keywords...\n", len(resumes))

	// Get Claude API key
	apiKey := os.Getenv("CLAUDE_API_KEY")
	if apiKey == "" {
		log.Println("Warning: CLAUDE_API_KEY not set, skipping dynamic URL generation")
		return []string{}
	}

	// Create Claude client
	claudeClient := claude.NewClient(apiKey)

	// Use first resume for keyword extraction
	// TODO: Could merge keywords from all resumes
	selectedResume := resumes[0]
	fmt.Printf("  Analyzing: %s\n", selectedResume.Filename)

	keywords, err := resume.ExtractKeywords(selectedResume, claudeClient)
	if err != nil {
		log.Printf("Warning: Failed to extract keywords: %v", err)
		return []string{}
	}

	fmt.Printf("  Extracted keywords:\n")
	fmt.Printf("    Primary skills: %v\n", keywords.PrimarySkills)
	fmt.Printf("    Roles: %v\n", keywords.Roles)
	fmt.Printf("    Search terms: %d generated\n", len(keywords.SearchKeywords))

	// Get preferred location from config
	location := "melbourne" // Default
	if len(prof.Locations) > 0 {
		location = prof.Locations[0]
	}

	// Generate URLs
	urls := resume.GenerateSearchURLs(keywords, location)

	return urls
}

func init() {
	scanCmd.Flags().StringVarP(&scanBoard, "board", "b", "all", "Job board to scan: all, seek, linkedin, indeed")
	scanCmd.Flags().IntVarP(&scanLimit, "limit", "n", 0, "Maximum search URLs per board (0 = all)")
}

// boardWanted reports whether the --board filter includes the named board.
func boardWanted(name string) bool {
	switch strings.ToLower(strings.TrimSpace(scanBoard)) {
	case "", "all":
		return true
	default:
		return strings.ToLower(strings.TrimSpace(scanBoard)) == name
	}
}

// limitURLs applies the --limit cap to a board's search URLs.
func limitURLs(urls []string) []string {
	if scanLimit > 0 && len(urls) > scanLimit {
		return urls[:scanLimit]
	}
	return urls
}
