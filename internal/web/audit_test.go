package web

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"vandyke.thor.edu/vandyke/internal/config"
	"vandyke.thor.edu/vandyke/internal/ratelimit"
	"vandyke.thor.edu/vandyke/internal/store"
)

func TestAddDialogSharesTagsAndPersonDatalist(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	if _, err := st.CreateEntry(context.Background(), "datalist", "suggestion", "Datalist Person", nil); err != nil {
		t.Fatalf("CreateEntry: %v", err)
	}
	tags, err := st.ListTags(context.Background())
	if err != nil {
		t.Fatalf("ListTags: %v", err)
	}

	paths := []string{"/", "/entries", "/stats", "/words", "/photos", "/tags", "/tags/typo"}
	for _, path := range paths {
		status, _, body := fetch(t, srv, path, nil)
		if status != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", path, status)
		}
		if !strings.Contains(body, `href="/tags"`) || !strings.Contains(body, `>Tags</a>`) {
			t.Errorf("%s masthead has no Tags link", path)
		}
		if !strings.Contains(body, `list="person-options"`) ||
			!strings.Contains(body, `<datalist id="person-options">`) ||
			!strings.Contains(body, `<option value="Datalist Person"></option>`) {
			t.Errorf("%s add dialog is missing the person datalist", path)
		}
		for _, tag := range tags {
			want := `name="tags" value="` + strconv.FormatInt(tag.ID, 10) + `"`
			if !strings.Contains(body, want) {
				t.Errorf("%s add dialog is missing tag checkbox %s", path, want)
			}
		}
	}
}

func TestCreateEntryAssignsTags(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	ctx := context.Background()
	typo := tagIDFor(t, st, "typo")
	misheard := tagIDFor(t, st, "misheard")

	form := url.Values{
		"word":    {"met-tag-hx"},
		"meaning": {"tagged via htmx"},
		"tags":    []string{strconv.FormatInt(typo, 10), strconv.FormatInt(misheard, 10)},
	}
	status, _, body := postForm(t, srv, form, map[string]string{"HX-Request": "true"})
	if status != http.StatusOK {
		t.Fatalf("HTMX create status = %d, want 200", status)
	}
	if !strings.Contains(body, "met-tag-hx") {
		t.Fatal("HTMX response lost the new entry")
	}
	for _, slug := range []string{"typo", "misheard"} {
		if !strings.Contains(body, `href="/tags/`+slug+`"`) {
			t.Errorf("HTMX response has no canonical tag chip for %s", slug)
		}
	}

	page, err := st.ListEntries(ctx, storeListParams("met-tag-hx"))
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	if len(page.Entries) != 1 {
		t.Fatalf("matching entries = %d, want 1", len(page.Entries))
	}
	got, err := st.EntryTags(ctx, page.Entries[0].ID)
	if err != nil {
		t.Fatalf("EntryTags: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("assigned tags = %d, want 2", len(got))
	}

	// No-JavaScript submissions also keep the selected tags.
	noJS := url.Values{
		"word":    {"met-tag-nojs"},
		"meaning": {"tagged without javascript"},
		"tags":    []string{strconv.FormatInt(typo, 10)},
	}
	status, headers, _ := postForm(t, srv, noJS, nil)
	if status != http.StatusSeeOther {
		t.Fatalf("no-js create status = %d, want 303", status)
	}
	if headers.Get("Location") != "/?added=1" {
		t.Fatalf("no-js redirect = %q", headers.Get("Location"))
	}
	page, err = st.ListEntries(ctx, storeListParams("met-tag-nojs"))
	if err != nil || len(page.Entries) != 1 {
		t.Fatalf("no-js entry lookup = %v (%v)", page, err)
	}
	got, err = st.EntryTags(ctx, page.Entries[0].ID)
	if err != nil || len(got) != 1 || got[0].Slug != "typo" {
		t.Fatalf("no-js assigned tags = %+v (%v)", got, err)
	}
}

func TestAddEntryValidationErrorKeepsSelectedTags(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	typo := tagIDFor(t, st, "typo")

	form := url.Values{
		"word":    {""},
		"meaning": {"missing word"},
		"tags":    []string{strconv.FormatInt(typo, 10)},
	}
	status, _, body := postForm(t, srv, form, nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", status)
	}
	if !strings.Contains(body, "Word is required") {
		t.Fatal("validation error is missing its message")
	}
	if !strings.Contains(body, `name="tags" value="`+strconv.FormatInt(typo, 10)+`" checked`) {
		t.Fatal("re-rendered add dialog did not keep the selected tag checked")
	}
}

func TestEntryPersonChipsLinkToPersonPage(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	entry := makeEntry(t, st, "persoon", "person", "Marieke Test", "2024-04-05")

	wantLink := `class="person-chip" href="/p/Marieke%20Test">Marieke Test</a>`
	_, _, ledger := fetch(t, srv, "/entries?per_page=100", nil)
	if !strings.Contains(ledger, wantLink) {
		t.Errorf("ledger row person chip is not a link to the person page: %s", ledger)
	}
	_, _, permalink := fetch(t, srv, "/e/"+strconv.FormatInt(entry.ID, 10), nil)
	if !strings.Contains(permalink, wantLink) {
		t.Errorf("permalink person chip is not a link to the person page: %s", permalink)
	}
}

func storeListParams(query string) store.ListParams {
	return store.ListParams{Query: query, PerPage: 100}
}

func TestPublicEntryCreationAuditedWithIPAndEntity(t *testing.T) {
	srv, st := newTestWebWithStore(t, config.Umami{}, ratelimit.New(1000, 100))
	status, _, _ := postForm(t, srv, url.Values{
		"word":    {"audit-public"},
		"meaning": {"created via the public form"},
		"person":  {"Public Person"},
	}, map[string]string{"User-Agent": "WebAudit/1.0"})
	if status != http.StatusSeeOther {
		t.Fatalf("create status = %d, want 303", status)
	}
	page, err := st.ListEntries(context.Background(), storeListParams("audit-public"))
	if err != nil || len(page.Entries) != 1 {
		t.Fatalf("created entry lookup = %+v (%v)", page, err)
	}
	entry := page.Entries[0]

	rows, err := st.ListAudit(context.Background(), store.AuditFilter{Action: "entry.create"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if rows.Total != 1 || len(rows.Entries) != 1 {
		t.Fatalf("entry.create audit rows = %d, want 1", rows.Total)
	}
	row := rows.Entries[0]
	if row.ActorType != "anonymous" || row.AuthMethod != "none" || row.Outcome != "success" {
		t.Fatalf("actor/outcome fields = %+v", row)
	}
	if row.EntityType != "entry" || row.EntityID != strconv.FormatInt(entry.ID, 10) {
		t.Fatalf("entity = %q #%q, want entry #%d", row.EntityType, row.EntityID, entry.ID)
	}
	if row.IP == "" {
		t.Fatal("public entry audit row has no IP")
	}
	if row.UserAgent != "WebAudit/1.0" {
		t.Fatalf("user agent = %q, want WebAudit/1.0", row.UserAgent)
	}
	if !strings.Contains(row.Metadata, `"word":"audit-public"`) ||
		!strings.Contains(row.Metadata, `"person":"Public Person"`) {
		t.Fatalf("metadata = %q, want safe entry fields", row.Metadata)
	}

	// A rejected submission is recorded as a failure with no entry created.
	status, _, _ = postForm(t, srv, url.Values{"word": {""}, "meaning": {"missing word"}}, nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("invalid create status = %d, want 422", status)
	}
	rows, err = st.ListAudit(context.Background(), store.AuditFilter{Action: "entry.create", Outcome: "failure"})
	if err != nil || rows.Total != 1 {
		t.Fatalf("failed entry.create audits = %+v (%v)", rows, err)
	}
	if rows.Entries[0].EntityType != "entry" || rows.Entries[0].EntityID != "" {
		t.Fatalf("rejected entry audit entity = %+v", rows.Entries[0])
	}
}
