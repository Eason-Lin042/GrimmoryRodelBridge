package adapter

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"grimmoryrodelbridge/internal/grimmory"
)

// Catalog responses share the existing authenticated integration fixture. All
// mutations/counters are protected by mockGrimmory.mu in its HTTP handler.
type catalogFixture struct {
	books               []grimmory.Book
	visible             map[int64]map[int64]bool
	collections         map[string][]grimmory.Collection
	magic               map[int64]map[int64]bool
	pages, ids, details int
	queries             []url.Values
	onPage              func(int)
	failPage            int
	failIDs             bool
	mediaPaths          []string
}

func catalogTestBook(id int64) grimmory.Book {
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(id) * time.Second)
	return grimmory.Book{ID: id, LibraryID: 11, Title: fmt.Sprintf("Book %05d", id), Added: &stamp,
		Primary:  &grimmory.File{ID: 100000 + id, BookID: id, Type: "EPUB", IsBook: true},
		Metadata: grimmory.Metadata{Title: fmt.Sprintf("Book %05d", id), Authors: []string{fmt.Sprintf("Author %05d", id)}, Series: fmt.Sprintf("Series %05d", id)},
		Shelves:  []grimmory.Collection{{ID: 111, Name: "Own shelf", UserID: 1}}}
}
func newCatalogRig(t *testing.T, n int) (*rig, *catalogFixture) {
	t.Helper()
	r := newRig(t)
	c := &catalogFixture{visible: map[int64]map[int64]bool{}, failPage: -1, magic: map[int64]map[int64]bool{777: {1: true}, 888: {}}, collections: map[string][]grimmory.Collection{
		"/api/v1/libraries":  {{ID: 11, Name: "Library & 中文"}, {ID: 12, Name: "Empty library"}},
		"/api/v1/shelves":    {{ID: 111, Name: "Own shelf", UserID: 1}, {ID: 222, Name: "Other public shelf", UserID: 2}},
		"/api/magic-shelves": {{ID: 777, Name: "Smart shelf"}, {ID: 888, Name: "Empty magic shelf"}},
	}}
	for id := 1; id <= n; id++ {
		c.books = append(c.books, catalogTestBook(int64(id)))
	}
	r.m.catalog = c
	return r, c
}
func (c *catalogFixture) serve(w http.ResponseWriter, r *http.Request, user int64, u *mockUser, respond func(any)) bool {
	if strings.HasPrefix(r.URL.Path, "/api/v1/media/book/") {
		c.mediaPaths = append(c.mediaPaths, r.URL.Path)
		if strings.Contains(r.URL.Path, "/audiobook-") {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("synthetic image"))
		} else {
			w.WriteHeader(404)
		}
		return true
	}
	if values, ok := c.collections[r.URL.Path]; ok {
		respond(values)
		return true
	}
	if r.URL.Path == "/api/v1/books/page" || r.URL.Path == "/api/v1/books/ids" {
		v := r.URL.Query()
		c.queries = append(c.queries, v)
		filtered := []grimmory.Book{}
		for _, b := range c.books {
			if u.blocked || c.visible[user] != nil && !c.visible[user][b.ID] {
				continue
			}
			match := true
			for _, facet := range v["facet"] {
				key, value, _ := strings.Cut(facet, ":")
				switch key {
				case "file_type":
					_, err := b.EPUBFile(0)
					match = match && value == "EPUB" && err == nil
				case "library":
					match = match && strconv.FormatInt(b.LibraryID, 10) == value
				case "author":
					found := false
					for _, author := range b.Metadata.Authors {
						found = found || strings.EqualFold(author, value)
					}
					match = match && found
				case "series":
					match = match && strings.EqualFold(b.Metadata.Series, value)
				case "shelf":
					if strings.HasPrefix(value, "magic:") {
						id, _ := strconv.ParseInt(strings.TrimPrefix(value, "magic:"), 10, 64)
						match = match && c.magic[id][b.ID]
					} else {
						found := false
						for _, shelf := range b.Shelves {
							found = found || strconv.FormatInt(shelf.ID, 10) == value
						}
						match = match && found
					}
				default:
					match = false
				}
			}
			if search := strings.ToLower(v.Get("query")); search != "" {
				match = match && strings.Contains(strings.ToLower(b.Name()+" "+strings.Join(b.Metadata.Authors, " ")+" "+b.Metadata.Series), search)
			}
			if match {
				filtered = append(filtered, b)
			}
		}
		sort.Slice(filtered, func(i, j int) bool {
			if v.Get("sort") == "-addedOn" {
				return filtered[i].ID > filtered[j].ID
			}
			return filtered[i].ID < filtered[j].ID
		})
		if strings.HasSuffix(r.URL.Path, "/ids") {
			c.ids++
			if c.failIDs {
				w.WriteHeader(503)
				return true
			}
			ids := []int64{}
			for _, b := range filtered {
				ids = append(ids, b.ID)
			}
			respond(ids)
			return true
		}
		c.pages++
		page, _ := strconv.Atoi(v.Get("page"))
		size, _ := strconv.Atoi(v.Get("size"))
		if page == c.failPage {
			w.WriteHeader(503)
			return true
		}
		if size <= 0 {
			w.WriteHeader(400)
			return true
		}
		p := grimmory.Page{}
		p.Page.Number = page
		p.Page.TotalElements = int64(len(filtered))
		p.Page.TotalPages = (len(filtered) + size - 1) / size
		start := min(page*size, len(filtered))
		end := min(start+size, len(filtered))
		p.Content = filtered[start:end]
		if c.onPage != nil {
			c.onPage(page)
		}
		respond(p)
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/books/") {
		id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v1/books/"), 10, 64)
		if err == nil {
			c.details++
			for _, b := range c.books {
				if b.ID == id {
					if u.blocked || c.visible[user] != nil && !c.visible[user][id] {
						w.WriteHeader(403)
					} else {
						respond(b)
					}
					return true
				}
			}
			w.WriteHeader(404)
			return true
		}
	}
	return false
}
func readFeed(t *testing.T, r *rig, token, path string) atomFeed {
	t.Helper()
	response := r.request("GET", path, token, nil, nil)
	assertCode(t, response, 200)
	var feed atomFeed
	if err := xml.Unmarshal(response.Body.Bytes(), &feed); err != nil {
		t.Fatal(err, response.Body.String())
	}
	return feed
}
func xmlValue(t *testing.T, body, space, local string) string {
	t.Helper()
	decoder := xml.NewDecoder(strings.NewReader(body))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Space == space && start.Name.Local == local {
			var value string
			if err := decoder.DecodeElement(&value, &start); err != nil {
				t.Fatal(err)
			}
			return value
		}
	}
}
func feedPath(t *testing.T, link atomLink) string {
	t.Helper()
	u, err := url.Parse(link.Href)
	if err != nil {
		t.Fatal(err)
	}
	return u.RequestURI()
}

func TestOPDSRootDiscoveryAndValidation(t *testing.T) {
	r, _ := newCatalogRig(t, 2)
	token := r.login(t, "alice")
	root := readFeed(t, r, token, "/opds")
	if len(root.Entries) != 8 || root.ID != "urn:grimmory-adapter:"+r.a.instance {
		t.Fatalf("wrong root: %+v", root)
	}
	for _, entry := range root.Entries {
		if len(entry.Links) != 1 || entry.Links[0].Rel != "subsection" {
			t.Fatal(entry)
		}
		readFeed(t, r, token, feedPath(t, entry.Links[0]))
	}
	search := r.request("GET", "/opds/search.opds", token, nil, nil)
	assertCode(t, search, 200)
	var description searchDescription
	if err := xml.Unmarshal(search.Body.Bytes(), &description); err != nil {
		t.Fatal(err)
	}
	if description.URL.Template != "http://adapter.test/opds/catalog?q={searchTerms}" || description.URL.Type != atomType {
		t.Fatal(description)
	}
	for _, path := range []string{"/opds/catalog?page=-1", "/opds/catalog?size=101", "/opds/catalog?page=bad", "/opds/catalog?page=0&page=1", "/opds/catalog?author=A&series=B", "/opds/catalog?libraryId=0", "/opds/authors?q=A", "/opds/surprise?page=1"} {
		assertCode(t, r.request("GET", path, token, nil, nil), 400)
	}
	assertCode(t, r.request("GET", "/opds/catalog", "", nil, nil), 401)
	assertCode(t, r.request("GET", "/opds/unknown", token, nil, nil), 404)
}

func TestOPDSMetadataFormatsAndStableIdentity(t *testing.T) {
	r, c := newCatalogRig(t, 4)
	token := r.login(t, "alice")
	c.books[0].Metadata = grimmory.Metadata{Title: "中文 & <Title>", Authors: []string{"A & B", "作者: 二"}, Description: "<p>Plain & escaped</p>", Publisher: "P & Q", Language: "zh-Hans", Categories: []string{"类别 & X"}, ISBN10: "0123456789", Series: "系列 & S", SeriesNumber: number(2.5), CoverUpdated: c.books[0].Added}
	c.books[1].Alternatives = []grimmory.File{*c.books[1].Primary}
	c.books[1].Primary = &grimmory.File{ID: 900, BookID: 2, Type: "PDF"}
	c.books[2].Alternatives = []grimmory.File{{ID: 901, BookID: 3, Type: "EPUB"}}
	c.books[3].Supplementary = []grimmory.File{*c.books[3].Primary}
	c.books[3].Primary = &grimmory.File{ID: 902, BookID: 4, Type: "PDF"}
	response := r.request("GET", "/opds/catalog", token, nil, nil)
	assertCode(t, response, 200)
	f := readFeed(t, r, token, "/opds/catalog")
	if len(f.Entries) != 3 {
		t.Fatal("format filter failed", len(f.Entries))
	}
	b := f.Entries[2]
	if b.Title != c.books[0].Metadata.Title || len(b.Authors) != 2 || b.Authors[1].Name != "作者: 二" || b.Summary != c.books[0].Metadata.Description || len(b.Categories) != 1 || len(b.Meta) != 2 {
		t.Fatal(b)
	}
	if b.ID != fmt.Sprintf("urn:grimmory:%s:book:1", r.a.instance) || b.Links[0].Href != "http://adapter.test/books/1/epub" {
		t.Fatal(b)
	}
	if len(b.Links) != 3 || !strings.Contains(b.Links[2].Href, "/thumbnail?v=") {
		t.Fatal("missing artwork", b.Links)
	}
	for _, field := range []struct{ name, value string }{{"publisher", "P & Q"}, {"language", "zh-Hans"}, {"identifier", "urn:isbn:0123456789"}} {
		if got := xmlValue(t, response.Body.String(), "http://purl.org/dc/terms/", field.name); got != field.value {
			t.Fatal(field.name, got)
		}
	}
	legacy := readFeed(t, r, token, "/opds?page=0")
	if len(legacy.Entries) != len(f.Entries) || legacy.Entries[2].ID != b.ID {
		t.Fatal("legacy page changed identity")
	}
	if _, exists, err := r.a.DB.Revision(context.Background(), 1); err != nil || exists {
		t.Fatal("browsing pinned an EPUB", err)
	}
	if len(r.m.contentPaths) != 0 || len(r.m.writes) != 0 {
		t.Fatal("browsing read content or changed progress")
	}
}

func TestOPDSPagingScopesAndEmptyCategories(t *testing.T) {
	r, c := newCatalogRig(t, 125)
	token := r.login(t, "alice")
	for i := 0; i < 10; i++ {
		c.books[i].Primary.Type = "PDF"
	}
	f := readFeed(t, r, token, "/opds/catalog?libraryId=11&size=50&page=1")
	if len(f.Entries) != 50 {
		t.Fatal("page was filtered after pagination", len(f.Entries))
	}
	seen := map[string]bool{}
	for _, link := range f.Links {
		if link.Rel == "first" || link.Rel == "last" || link.Rel == "next" || link.Rel == "previous" {
			seen[link.Rel] = true
			target, _ := url.Parse(link.Href)
			if target.Query().Get("libraryId") != "11" || target.Query().Get("size") != "50" {
				t.Fatal(link)
			}
		}
	}
	if len(seen) != 4 {
		t.Fatal("incomplete pagination", seen)
	}
	response := r.request("GET", "/opds/catalog?libraryId=11&size=50&page=1", token, nil, nil)
	if xmlValue(t, response.Body.String(), "http://a9.com/-/spec/opensearch/1.1/", "totalResults") != "115" {
		t.Fatal("wrong count")
	}
	if got := readFeed(t, r, token, "/opds/catalog?author="+url.QueryEscape("Author 00011")); len(got.Entries) != 1 {
		t.Fatal(got)
	}
	if got := readFeed(t, r, token, "/opds/catalog?series="+url.QueryEscape("Series 00011")); len(got.Entries) != 1 {
		t.Fatal(got)
	}
	if got := readFeed(t, r, token, "/opds/catalog?q=00011"); len(got.Entries) != 1 {
		t.Fatal(got)
	}
	for _, path := range []string{"/opds/libraries", "/opds/shelves"} {
		if got := readFeed(t, r, token, path); len(got.Entries) != 1 {
			t.Fatal(path, got)
		}
	}
	if got := readFeed(t, r, token, "/opds/magic-shelves"); len(got.Entries) != 0 {
		t.Fatal("PDF-only magic shelf was exposed", got)
	}
	c.magic[777][11] = true
	if got := readFeed(t, r, token, "/opds/magic-shelves"); len(got.Entries) != 1 {
		t.Fatal(got)
	}
	for _, path := range []string{"/opds/catalog?libraryId=999", "/opds/catalog?shelfId=999", "/opds/catalog?shelfId=222", "/opds/catalog?magicShelfId=999"} {
		assertCode(t, r.request("GET", path, token, nil, nil), 403)
	}
	if got := readFeed(t, r, token, "/opds/catalog?q=missing"); len(got.Entries) != 0 {
		t.Fatal(got)
	}
	for _, q := range c.queries {
		if !strings.Contains(strings.Join(q["facet"], ","), "file_type:EPUB") {
			t.Fatal("unfiltered upstream request", q)
		}
	}
}

func TestOPDSScopedFeedIdentity(t *testing.T) {
	r, _ := newCatalogRig(t, 2)
	token := r.login(t, "alice")
	ids := map[string]string{}
	for _, scope := range []string{"shelfId=111", "libraryId=11", "author=A", "author=B", "series=A", "author=A&q=one", "author=A&q=two"} {
		path := "/opds/catalog?" + scope
		id := readFeed(t, r, token, path).ID
		if other, exists := ids[id]; exists {
			t.Errorf("%s and %s share feed ID %q", scope, other, id)
		}
		ids[id] = scope
	}
	if readFeed(t, r, token, "/opds/catalog?shelfId=111&page=1&size=1").ID != readFeed(t, r, token, "/opds/catalog?shelfId=111").ID {
		t.Fatal("pagination changed feed identity")
	}
}

func TestOPDSCaseInsensitiveCategories(t *testing.T) {
	r, c := newCatalogRig(t, 2)
	token := r.login(t, "alice")
	c.books[0].Metadata.Authors = []string{"Alice", "ALICE"}
	c.books[1].Metadata.Authors = []string{"alice"}
	c.books[0].Metadata.Series, c.books[1].Metadata.Series = "Stories", "STORIES"
	for path, title := range map[string]string{"/opds/authors": "Alice", "/opds/series": "Stories"} {
		entries := readFeed(t, r, token, path).Entries
		if len(entries) != 1 || entries[0].Title != title || entries[0].Content != "2 EPUB books" {
			t.Errorf("%s: wrong groups or counts: %+v", path, entries)
			continue
		}
		if books := readFeed(t, r, token, feedPath(t, entries[0].Links[0])); len(books.Entries) != 2 {
			t.Errorf("%s: book count does not match the navigation link", path)
		}
	}
}

func TestOPDSMagicShelvesSkipCatalogScan(t *testing.T) {
	r, c := newCatalogRig(t, 1)
	token := r.login(t, "alice")
	c.failPage = 0
	f := readFeed(t, r, token, "/opds/magic-shelves")
	if c.pages != 0 || len(f.Entries) != 1 || f.Entries[0].Content != "1 EPUB books" {
		t.Fatal("magic shelves should only need collection and ID queries", c.pages, f.Entries)
	}
}

func TestOPDSVisibilityAndAgeDuringRefresh(t *testing.T) {
	r, c := newCatalogRig(t, 101)
	token := r.login(t, "alice")
	var firstPage time.Time
	c.onPage = func(page int) {
		if page == 0 {
			firstPage = time.Now()
		} else {
			// Only the last book is still visible after fetching the second page.
			c.visible[1] = map[int64]bool{101: true}
		}
	}
	f := readFeed(t, r, token, "/opds/authors")
	if len(f.Entries) != 1 || f.Entries[0].Title != "Author 00101" {
		t.Errorf("returned %d author entries after access was restricted", len(f.Entries))
	}
	if r.a.catalog.entries[1].expires.After(firstPage.Add(catalogCacheTTL)) {
		t.Error("the refresh duration extended the cache lifetime")
	}
}

// Cancel the first request only once the second one joins its in-flight refresh.
type cancelLeaderOnWait struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelLeaderOnWait) Done() <-chan struct{} {
	c.cancel()
	return c.Context.Done()
}

func TestOPDSWaiterRecoversFromCanceledRefresh(t *testing.T) {
	r, c := newCatalogRig(t, 1)
	token := r.login(t, "alice")
	s, err := r.a.DB.ByToken(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	leader, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	c.onPage = func(int) {
		if c.pages == 1 {
			close(started)
			<-leader.Done()
		}
	}
	finished := make(chan error, 1)
	go func() {
		_, err := r.a.catalogBooks(leader, s)
		finished <- err
	}()
	select {
	case <-started:
	case err := <-finished:
		t.Fatal("refresh ended before the first page", err)
	}
	books, err := r.a.catalogBooks(cancelLeaderOnWait{t.Context(), cancel}, s)
	if leaderErr := <-finished; leaderErr == nil || leader.Err() != context.Canceled {
		t.Fatal("first request was not canceled", leaderErr)
	}
	if err != nil || len(books) != 1 || c.pages != 2 {
		t.Fatal("waiting client did not recover", err, len(books), c.pages)
	}
}

func TestOPDSCompleteLargeCatalogCache(t *testing.T) {
	r, c := newCatalogRig(t, 10000)
	token := r.login(t, "alice")
	first := readFeed(t, r, token, "/opds/authors?size=100")
	last := readFeed(t, r, token, "/opds/authors?size=100&page=99")
	series := readFeed(t, r, token, "/opds/series?size=100&page=99")
	if len(first.Entries) != 100 || len(last.Entries) != 100 || len(series.Entries) != 100 || last.Entries[99].Title != "Author 10000" || series.Entries[99].Title != "Series 10000" {
		t.Fatal("navigation was truncated")
	}
	if c.pages != 100 || c.ids != 3 || c.details != 0 {
		t.Fatal("navigation did not reuse the projection", c.pages, c.ids, c.details)
	}
	r.a.catalog.mu.Lock()
	if r.a.catalog.bytes <= 0 || r.a.catalog.bytes > catalogCacheLimit {
		t.Fatal("invalid cache accounting", r.a.catalog.bytes)
	}
	r.a.catalog.entries[1].expires = time.Now().Add(-time.Second)
	r.a.catalog.mu.Unlock()
	readFeed(t, r, token, "/opds/series")
	if c.pages != 200 {
		t.Fatal("expired projection reused", c.pages)
	}
}

func TestOPDSCachePermissionsFailuresAndCapacity(t *testing.T) {
	r, c := newCatalogRig(t, 101)
	alice := r.login(t, "alice")
	bob := r.login(t, "bob")
	readFeed(t, r, alice, "/opds/authors")
	c.visible[1] = map[int64]bool{1: true}
	if got := readFeed(t, r, alice, "/opds/authors"); len(got.Entries) != 1 {
		t.Fatal("cached metadata leaked a removed book", got)
	}
	if got := readFeed(t, r, bob, "/opds/authors"); len(got.Entries) != 50 {
		t.Fatal("users shared visibility", got)
	}
	c.failIDs = true
	assertCode(t, r.request("GET", "/opds/authors", alice, nil, nil), 503)
	c.failIDs = false
	r.a.catalog.mu.Lock()
	r.a.catalog.entries[2].expires = time.Now().Add(-time.Second)
	r.a.catalog.mu.Unlock()
	c.failPage = 1
	response := r.request("GET", "/opds/authors", bob, nil, nil)
	assertCode(t, response, 503)
	if strings.Contains(response.Body.String(), "<feed") {
		t.Fatal("partial catalog returned on failure")
	}
	c.failPage = -1
	// Apply capacity pressure without allocating a 64 MiB test string.
	r.a.catalog.mu.Lock()
	old := r.a.catalog.entries[1]
	old.bytes = catalogCacheLimit
	old.used = time.Now().Add(-time.Minute)
	delete(r.a.catalog.entries, 2)
	r.a.catalog.bytes = catalogCacheLimit
	r.a.catalog.mu.Unlock()
	readFeed(t, r, bob, "/opds/series")
	r.a.catalog.mu.Lock()
	defer r.a.catalog.mu.Unlock()
	if r.a.catalog.entries[1] != nil || r.a.catalog.bytes > catalogCacheLimit {
		t.Fatal("cache did not evict the oldest projection")
	}
}

func TestOPDSConcurrentNavigationRefresh(t *testing.T) {
	r, c := newCatalogRig(t, 101)
	token := r.login(t, "alice")
	var wg sync.WaitGroup
	errors := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			response := r.request("GET", "/opds/authors", token, nil, nil)
			if response.Code != 200 {
				errors <- response.Body.String()
			}
		}()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		t.Fatal(err)
	}
	if c.pages != 2 {
		t.Fatal("concurrent requests built duplicate projections", c.pages)
	}
}

func TestOPDSArtworkFallbackAndAuthorization(t *testing.T) {
	r, c := newCatalogRig(t, 1)
	token := r.login(t, "alice")
	for _, kind := range []string{"cover", "thumbnail"} {
		response := r.request("GET", "/books/1/"+kind, token, nil, nil)
		assertCode(t, response, 200)
		if response.Body.String() != "synthetic image" || c.mediaPaths[len(c.mediaPaths)-1] != "/api/v1/media/book/1/audiobook-"+kind {
			t.Fatal("audiobook artwork fallback failed", c.mediaPaths)
		}
	}
	paths := len(c.mediaPaths)
	c.visible[1] = map[int64]bool{}
	assertCode(t, r.request("GET", "/books/1/thumbnail", token, nil, nil), 403)
	if len(c.mediaPaths) != paths {
		t.Fatal("unauthorized artwork fetched")
	}
}
