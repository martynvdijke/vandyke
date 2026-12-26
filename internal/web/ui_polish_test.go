package web

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"vandyke.thor.edu/vandyke/internal/config"
	"vandyke.thor.edu/vandyke/internal/ratelimit"
)

func TestPermalinkSharedChromeNeighborsAndActions(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	clearLedger(t, st)

	first := makeEntry(t, st, "eerste", "first", "", "2024-01-01")
	middle := makeEntry(t, st, "tweede", "second", "Marieke", "2024-02-01")
	last := makeEntry(t, st, "derde", "third", "", "2024-03-01")

	status, _, body := fetch(t, srv, "/e/"+strconv.FormatInt(middle.ID, 10), nil)
	if status != http.StatusOK {
		t.Fatalf("permalink status = %d", status)
	}
	for _, want := range []string{
		`class="masthead"`,
		`class="footer"`,
		`href="/stats"`,
		`href="/words"`,
		`href="/photos"`,
		`href="/tags"`,
		`href="/api/v1/entries"`,
		`href="/admin/login"`,
		`Add entry`,
		`href="/e/` + strconv.FormatInt(first.ID, 10) + `" rel="prev"`,
		`href="/e/` + strconv.FormatInt(last.ID, 10) + `" rel="next"`,
		`More from Marieke`,
		`href="/p/Marieke"`,
		`href="/random"`,
		`Surprise me`,
		`id="add-dialog"`,
		`id="info-dialog"`,
		`rel="canonical"`,
		`property="og:url"`,
		`application/ld+json`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("permalink missing %q", want)
		}
	}

	_, _, firstPage := fetch(t, srv, "/e/"+strconv.FormatInt(first.ID, 10), nil)
	if !strings.Contains(firstPage, "Oldest slip") || strings.Contains(firstPage, `rel="prev"`) {
		t.Error("oldest permalink should show no previous entry")
	}
	if !strings.Contains(firstPage, `href="/e/`+strconv.FormatInt(middle.ID, 10)+`" rel="next"`) {
		t.Error("oldest permalink has no next link")
	}

	_, _, lastPage := fetch(t, srv, "/e/"+strconv.FormatInt(last.ID, 10), nil)
	if !strings.Contains(lastPage, "Newest slip") || strings.Contains(lastPage, `rel="next"`) {
		t.Error("newest permalink should show no next entry")
	}
	if !strings.Contains(lastPage, `href="/e/`+strconv.FormatInt(middle.ID, 10)+`" rel="prev"`) {
		t.Error("newest permalink has no previous link")
	}
}

func TestYearReviewMonthLabelsLinksAndActiveMonths(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	clearLedger(t, st)

	makeEntry(t, st, "januari", "january", "", "2035-01-10")
	makeEntry(t, st, "maart", "march", "", "2035-03-05")
	makeEntry(t, st, "maart-twee", "march two", "", "2035-03-20")

	status, _, body := fetch(t, srv, "/y/2035", nil)
	if status != http.StatusOK {
		t.Fatalf("year status = %d", status)
	}
	for _, want := range []string{
		`<span class="bar-year" aria-hidden="true">Jan</span>`,
		`<span class="bar-year" aria-hidden="true">Mar</span>`,
		`aria-label="January 2035: 1 entry, open in the ledger"`,
		`aria-label="March 2035: 2 entries, open in the ledger"`,
		`href="/entries?year=2035&amp;from=2035-01-01&amp;to=2035-01-31"`,
		`href="/entries?year=2035&amp;from=2035-03-01&amp;to=2035-03-31"`,
		`aria-label="February 2035: no entries"`,
		`<th scope="row">January</th>`,
		`<th scope="row">March</th>`,
		">2<",
		"months with a slip",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("year page missing %q", want)
		}
	}
	if strings.Contains(body, `bar-year" aria-hidden="true">January<`) {
		t.Error("month axis still uses the full month name")
	}
}

func TestWordsSingleOccurrenceShowsOneDate(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	clearLedger(t, st)

	makeEntry(t, st, "eenmalig", "single", "", "2021-04-05")
	makeEntry(t, st, "tweemaal", "twice", "", "2021-04-05")
	makeEntry(t, st, "tweemaal", "twice again", "", "2022-06-07")

	status, _, single := fetch(t, srv, "/words?letter=E", nil)
	if status != http.StatusOK {
		t.Fatalf("words status = %d", status)
	}
	if strings.Count(single, `datetime="2021-04-05T00:00:00Z"`) != 1 {
		t.Errorf("single occurrence date rendered more than once")
	}
	if strings.Contains(single, "word-dates-dash") {
		t.Error("single-occurrence row still renders a date range dash")
	}

	_, _, twice := fetch(t, srv, "/words?letter=T", nil)
	if !strings.Contains(twice, "word-dates-dash") {
		t.Error("multi-occurrence row lost its date range")
	}
	if !strings.Contains(twice, `datetime="2022-06-07T00:00:00Z"`) || !strings.Contains(twice, `datetime="2021-04-05T00:00:00Z"`) {
		t.Error("multi-occurrence row is missing a boundary date")
	}
}

func TestEntriesHeadingFilterDrawerAndActiveChips(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	ctx := context.Background()
	clearLedger(t, st)

	tagged := makeEntry(t, st, "getagd", "tagged", "Marieke", "2024-03-01")
	makeEntry(t, st, "los", "loose", "", "2024-04-01")
	if err := st.SetEntryTags(ctx, tagged.ID, []int64{tagIDFor(t, st, "typo")}); err != nil {
		t.Fatalf("SetEntryTags: %v", err)
	}

	status, _, body := fetch(t, srv, "/entries", nil)
	if status != http.StatusOK {
		t.Fatalf("entries status = %d", status)
	}
	for _, want := range []string{
		`<p class="eyebrow">The ledger</p>`,
		`<h1 class="ledger-title">Search the ledger</h1>`,
		`<details class="filter-drawer" id="filter-drawer" open>`,
		`<summary class="filter-summary">`,
		`data-filter-count hidden>0</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/entries missing %q", want)
		}
	}

	status, _, filtered := fetch(t, srv, "/entries?q=getagd&year=2024&tag=typo&per_page=100", nil)
	if status != http.StatusOK {
		t.Fatalf("filtered entries status = %d", status)
	}
	for _, want := range []string{
		`data-filter-count>2</span>`,
		`class="filter-chip filter-chip-search"`,
		`Search: getagd`,
		`class="filter-chip filter-chip-year"`,
		`Year 2024`,
		`class="filter-chip filter-chip-tag"`,
		`Tag: typo`,
		`aria-label="Remove filter: Search: getagd"`,
		`aria-label="Remove filter: Tag: typo"`,
		`>Clear all</a>`,
		`<input type="hidden" name="tag" value="typo">`,
	} {
		if !strings.Contains(filtered, want) {
			t.Errorf("filtered /entries missing %q", want)
		}
	}

	// Removing the tag chip keeps the search and year but drops the tag.
	tagChip := `class="filter-chip filter-chip-tag" href="/entries?order=desc&amp;per_page=100&amp;q=getagd&amp;sort=created_at&amp;year=2024"`
	if !strings.Contains(filtered, tagChip) {
		t.Errorf("tag chip does not preserve the other filters: %.400s", filtered)
	}
	if !strings.Contains(filtered, `class="filter-clear" href="/entries">Clear all</a>`) {
		t.Error("clear-all link does not return to the bare ledger")
	}
	_ = tagged

	_, _, allChips := fetch(t, srv, "/entries?photo=1&year=2024&from=2024-01-01&to=2024-12-31&person=Marieke&per_page=100", nil)
	for _, want := range []string{
		`With photos`,
		`Year 2024`,
		`From 01 Jan 2024`,
		`To 31 Dec 2024`,
		`Person: Marieke`,
	} {
		if !strings.Contains(allChips, want) {
			t.Errorf("combined filter chips missing %q", want)
		}
	}
}

func TestNavCurrentSectionAndDiscoverabilityLinks(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	clearLedger(t, st)
	entry := makeEntry(t, st, "kast", "kassasysteem", "Marieke", "2024-01-01")

	cases := map[string]string{
		"/stats":     `class="nav-link is-current" href="/stats" aria-current="page"`,
		"/words":     `class="nav-link is-current" href="/words" aria-current="page"`,
		"/photos":    `class="nav-link is-current" href="/photos" aria-current="page"`,
		"/tags":      `class="nav-link is-current" href="/tags" aria-current="page"`,
		"/tags/typo": `class="nav-link is-current" href="/tags" aria-current="page"`,
	}
	for path, want := range cases {
		status, _, body := fetch(t, srv, path, nil)
		if status != http.StatusOK {
			t.Errorf("%s status = %d", path, status)
			continue
		}
		if !strings.Contains(body, want) {
			t.Errorf("%s did not mark its nav link current", path)
		}
		if !strings.Contains(body, `href="/random"`) {
			t.Errorf("%s footer has no random link", path)
		}
		if strings.Contains(body, `>Photographs</a>`) {
			t.Errorf("%s still uses the old footer label", path)
		}
	}

	status, _, photos := fetch(t, srv, "/photos", nil)
	if status != http.StatusOK || !strings.Contains(photos, "<title>Photos · vanDyke</title>") ||
		!strings.Contains(photos, `<h1 class="photos-title">Photos</h1>`) {
		t.Error("photos page title/heading not aligned on Photos")
	}

	status, _, home := fetch(t, srv, "/", nil)
	if status != http.StatusOK {
		t.Fatalf("home status = %d", status)
	}
	for _, want := range []string{
		`aria-current="page">vanDyke</a>`,
		`href="/entries">All entries`,
		`href="/random">Another at random`,
		`href="/random">Surprise me</a>`,
	} {
		if !strings.Contains(home, want) {
			t.Errorf("home missing %q", want)
		}
	}

	_, _, permalink := fetch(t, srv, "/e/"+strconv.FormatInt(entry.ID, 10), nil)
	if !strings.Contains(permalink, `href="/random">Surprise me</a>`) {
		t.Error("permalink has no random-entry action")
	}
}
