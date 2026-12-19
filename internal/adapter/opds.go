package adapter

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"grimmoryrodelbridge/internal/grimmory"
	"grimmoryrodelbridge/internal/store"
)

const (
	atomType       = "application/atom+xml;profile=opds-catalog;kind=acquisition"
	navigationType = "application/atom+xml;profile=opds-catalog;kind=navigation"
	searchType     = "application/opensearchdescription+xml"
)

type atomLink struct {
	Rel   string `xml:"rel,attr"`
	Href  string `xml:"href,attr"`
	Type  string `xml:"type,attr,omitempty"`
	Title string `xml:"title,attr,omitempty"`
}
type atomAuthor struct {
	Name string `xml:"name"`
}
type atomCategory struct {
	Term string `xml:"term,attr"`
}
type atomMeta struct {
	Property string `xml:"property,attr"`
	ID       string `xml:"id,attr,omitempty"`
	Refines  string `xml:"refines,attr,omitempty"`
	Value    string `xml:",chardata"`
}
type atomEntry struct {
	ID         string         `xml:"id"`
	Title      string         `xml:"title"`
	Updated    string         `xml:"updated"`
	Authors    []atomAuthor   `xml:"author"`
	Summary    string         `xml:"summary,omitempty"`
	Content    string         `xml:"content,omitempty"`
	Publisher  string         `xml:"dc:publisher,omitempty"`
	Language   string         `xml:"dc:language,omitempty"`
	Identifier string         `xml:"dc:identifier,omitempty"`
	Categories []atomCategory `xml:"category"`
	Meta       []atomMeta     `xml:"meta"`
	Links      []atomLink     `xml:"link"`
}
type atomFeed struct {
	XMLName    xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	DC         string      `xml:"xmlns:dc,attr"`
	OpenSearch string      `xml:"xmlns:opensearch,attr"`
	ID         string      `xml:"id"`
	Title      string      `xml:"title"`
	Updated    string      `xml:"updated"`
	Total      *int64      `xml:"opensearch:totalResults,omitempty"`
	Start      *int        `xml:"opensearch:startIndex,omitempty"`
	Size       *int        `xml:"opensearch:itemsPerPage,omitempty"`
	Links      []atomLink  `xml:"link"`
	Entries    []atomEntry `xml:"entry"`
}
type searchDescription struct {
	XMLName     xml.Name `xml:"http://a9.com/-/spec/opensearch/1.1/ OpenSearchDescription"`
	Name        string   `xml:"ShortName"`
	Description string   `xml:"Description"`
	URL         struct {
		Type     string `xml:"type,attr"`
		Template string `xml:"template,attr"`
	} `xml:"Url"`
}
type opdsQuery struct {
	page, size          int
	query, scope, value string
}

func parseOPDSQuery(v url.Values) (opdsQuery, error) {
	q := opdsQuery{size: 50}
	for key, values := range v {
		if key == "accessToken" {
			continue
		}
		if len(values) != 1 {
			return q, fail("INVALID_OPDS_QUERY", 400)
		}
		switch key {
		case "page", "size":
			n, err := strconv.Atoi(values[0])
			if err != nil || key == "page" && (n < 0 || n >= 10000) || key == "size" && (n < 1 || n > 100) {
				return q, fail("INVALID_PAGE", 400)
			}
			if key == "page" {
				q.page = n
			} else {
				q.size = n
			}
		case "q":
			q.query = values[0]
		case "libraryId", "shelfId", "magicShelfId", "author", "series":
			if q.scope != "" || values[0] == "" {
				return q, fail("INVALID_OPDS_QUERY", 400)
			}
			q.scope, q.value = key, values[0]
			if strings.HasSuffix(key, "Id") {
				id, err := strconv.ParseInt(q.value, 10, 64)
				if err != nil || id <= 0 {
					return q, fail("INVALID_OPDS_QUERY", 400)
				}
				q.value = strconv.FormatInt(id, 10)
			}
		default:
			return q, fail("INVALID_OPDS_QUERY", 400)
		}
	}
	return q, nil
}

func (q opdsQuery) values() url.Values {
	v := url.Values{}
	if q.query != "" {
		v.Set("q", q.query)
	}
	if q.scope != "" {
		v.Set(q.scope, q.value)
	}
	v.Set("page", strconv.Itoa(q.page))
	v.Set("size", strconv.Itoa(q.size))
	return v
}
func (q opdsQuery) upstreamValues() url.Values {
	v := url.Values{"facet": {"file_type:EPUB"}}
	if q.query != "" {
		v.Set("query", q.query)
	}
	key := map[string]string{"libraryId": "library", "shelfId": "shelf", "magicShelfId": "shelf", "author": "author", "series": "series"}[q.scope]
	if key != "" {
		value := q.value
		if q.scope == "magicShelfId" {
			value = "magic:" + value
		}
		v.Add("facet", key+":"+value)
	}
	return v
}
func (a *Server) catalogPage(ctx context.Context, s store.Session, q opdsQuery, order string) (grimmory.Page, error) {
	v := q.upstreamValues()
	v.Set("sort", order)
	v.Set("page", strconv.Itoa(q.page))
	v.Set("size", strconv.Itoa(q.size))
	var p grimmory.Page
	err := a.upstreamJSON(ctx, s, "GET", "/api/v1/books/page?"+v.Encode(), nil, &p)
	return p, err
}
func (a *Server) catalogIDs(ctx context.Context, s store.Session, q opdsQuery) (map[int64]bool, error) {
	var ids []int64
	err := a.upstreamJSON(ctx, s, "GET", "/api/v1/books/ids?"+q.upstreamValues().Encode(), nil, &ids)
	if err != nil {
		return nil, err
	}
	result := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, fail("INVALID_UPSTREAM_CATALOG", 502)
		}
		result[id] = true
	}
	return result, nil
}

func (a *Server) feed(path, title, kind string, q opdsQuery) atomFeed {
	// Filters identify a feed. Page number and size only select a window into it.
	id := "urn:grimmory-adapter:" + a.instance
	if path != "/opds" {
		id += ":" + strings.TrimPrefix(path, "/opds/")
	}
	if q.scope != "" {
		id += ":" + q.scope + ":" + url.QueryEscape(strings.ToLower(q.value))
	}
	if q.query != "" {
		id += ":q:" + url.QueryEscape(q.query)
	}
	return atomFeed{DC: "http://purl.org/dc/terms/", OpenSearch: "http://a9.com/-/spec/opensearch/1.1/", ID: id, Title: title, Updated: time.Now().UTC().Format(time.RFC3339), Links: []atomLink{
		{Rel: "self", Href: a.Config.PublicURL + path + "?" + q.values().Encode(), Type: kind},
		{Rel: "start", Href: a.Config.PublicURL + "/opds", Type: navigationType},
		{Rel: "search", Href: a.Config.PublicURL + "/opds/search.opds", Type: searchType, Title: "Search"},
	}}
}
func (a *Server) pagination(f *atomFeed, path, kind string, q opdsQuery, total int64) {
	f.Total, f.Size = &total, &q.size
	start := q.page*q.size + 1
	f.Start = &start
	pages := int((total + int64(q.size) - 1) / int64(q.size))
	add := func(rel string, page int) {
		copy := q
		copy.page = page
		f.Links = append(f.Links, atomLink{Rel: rel, Href: a.Config.PublicURL + path + "?" + copy.values().Encode(), Type: kind})
	}
	if pages > 0 {
		add("first", 0)
		add("last", pages-1)
	}
	if q.page > 0 {
		add("previous", q.page-1)
	}
	if q.page+1 < pages {
		add("next", q.page+1)
	}
}

var opdsSections = []struct {
	path, title, summary string
	navigation           bool
}{
	{"catalog", "All Books", "Browse all available EPUB books", false},
	{"recent", "Recently Added", "Recently added books", false},
	{"libraries", "Libraries", "Browse books by library", true},
	{"shelves", "Shelves", "Browse your personal shelves", true},
	{"magic-shelves", "Magic Shelves", "Browse your smart, dynamic shelves", true},
	{"authors", "Authors", "Browse books by author", true},
	{"series", "Series", "Browse books by series", true},
	{"surprise", "Surprise Me", "25 random EPUB books from the catalog", false},
}

func (a *Server) opds(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	known := path == "/opds" || path == "/opds/search.opds"
	for _, section := range opdsSections {
		known = known || path == "/opds/"+section.path
	}
	if !known {
		http.NotFound(w, r)
		return
	}
	s, err := a.authenticate(r)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="GrimmoryRodelBridge"`)
		a.error(w, r, err, false)
		return
	}
	if _, err = a.user(r.Context(), s); err != nil {
		a.error(w, r, err, false)
		return
	}
	q, err := parseOPDSQuery(r.URL.Query())
	if err != nil {
		a.error(w, r, err, false)
		return
	}
	if path == "/opds/search.opds" {
		d := searchDescription{Name: "Grimmory", Description: "Search available EPUB books"}
		d.URL.Type, d.URL.Template = atomType, a.Config.PublicURL+"/opds/catalog?q={searchTerms}"
		a.writeOPDS(w, r, searchType, d)
		return
	}
	if path == "/opds" && !r.URL.Query().Has("page") {
		f := a.feed(path, "GrimmoryRodelBridge", navigationType, opdsQuery{})
		f.Links[0].Href = a.Config.PublicURL + "/opds"
		for _, section := range opdsSections {
			kind := atomType
			if section.navigation {
				kind = navigationType
			}
			f.Entries = append(f.Entries, atomEntry{ID: f.ID + ":" + section.path, Title: section.title, Updated: f.Updated, Content: section.summary, Links: []atomLink{{Rel: "subsection", Href: a.Config.PublicURL + "/opds/" + section.path, Type: kind}}})
		}
		a.writeOPDS(w, r, navigationType, f)
		return
	}
	if path == "/opds" || path == "/opds/catalog" || path == "/opds/recent" || path == "/opds/surprise" {
		f, e := a.acquisitionFeed(r.Context(), s, path, q)
		if e != nil {
			a.error(w, r, e, false)
			return
		}
		a.writeOPDS(w, r, atomType, f)
		return
	}
	if q.scope != "" || q.query != "" {
		a.error(w, r, fail("INVALID_OPDS_QUERY", 400), false)
		return
	}
	f, err := a.navigationFeed(r.Context(), s, path, q)
	if err != nil {
		a.error(w, r, err, false)
		return
	}
	a.writeOPDS(w, r, navigationType, f)
}

func (a *Server) writeOPDS(w http.ResponseWriter, r *http.Request, kind string, value any) {
	var out bytes.Buffer
	out.WriteString(xml.Header)
	if err := xml.NewEncoder(&out).Encode(value); err != nil {
		a.error(w, r, err, false)
		return
	}
	w.Header().Set("Content-Type", kind+";charset=utf-8")
	w.Write(out.Bytes())
}
func (a *Server) collections(ctx context.Context, s store.Session, scope string) ([]grimmory.Collection, error) {
	endpoint := map[string]string{"libraryId": "/api/v1/libraries", "shelfId": "/api/v1/shelves", "magicShelfId": "/api/magic-shelves"}[scope]
	var values []grimmory.Collection
	err := a.upstreamJSON(ctx, s, "GET", endpoint, nil, &values)
	if scope == "shelfId" {
		// Grimmory also returns other users' public shelves. Both navigation
		// and direct catalog links are limited to personal regular shelves.
		values = slices.DeleteFunc(values, func(c grimmory.Collection) bool { return c.UserID != s.UserID })
	}
	return values, err
}
func (a *Server) scopeTitle(ctx context.Context, s store.Session, q opdsQuery) (string, error) {
	switch q.scope {
	case "libraryId", "shelfId", "magicShelfId":
		values, err := a.collections(ctx, s, q.scope)
		if err != nil {
			return "", err
		}
		for _, value := range values {
			if strconv.FormatInt(value.ID, 10) == q.value {
				return value.Name, nil
			}
		}
		return "", fail("BOOK_ACCESS_DENIED", 403)
	case "author":
		return "Books by " + q.value, nil
	case "series":
		return q.value + " series", nil
	}
	return "Grimmory Catalog", nil
}
func (a *Server) acquisitionFeed(ctx context.Context, s store.Session, path string, q opdsQuery) (atomFeed, error) {
	title, err := a.scopeTitle(ctx, s, q)
	if err != nil {
		return atomFeed{}, err
	}
	order := "-addedOn"
	if path == "/opds/recent" {
		title = "Recently Added Books"
	}
	if path == "/opds/surprise" {
		if q.page != 0 {
			return atomFeed{}, fail("INVALID_PAGE", 400)
		}
		title, order, q.size = "Surprise Me", "random", 25
	}
	p, err := a.catalogPage(ctx, s, q, order)
	if err != nil {
		return atomFeed{}, err
	}
	f := a.feed(path, title, atomType, q)
	if path != "/opds/surprise" {
		a.pagination(&f, path, atomType, q, p.Page.TotalElements)
	}
	for _, listed := range p.Content {
		b, err := a.book(ctx, s, listed.ID)
		if err != nil {
			_, status := publicError(err)
			if status == 403 || status == 404 {
				continue
			}
			return atomFeed{}, err
		}
		// Catalog membership describes the available formats, not sync health.
		// In particular, a removed pinned file must never select a replacement.
		if _, err := b.EPUBFile(0); err != nil {
			continue
		}
		entry := atomEntry{ID: fmt.Sprintf("urn:grimmory:%s:book:%d", a.instance, b.ID), Title: b.Name(), Updated: f.Updated, Summary: b.Metadata.Description, Publisher: b.Metadata.Publisher, Language: b.Metadata.Language}
		if b.Added != nil {
			entry.Updated = b.Added.UTC().Format(time.RFC3339)
		}
		for _, author := range b.Metadata.Authors {
			entry.Authors = append(entry.Authors, atomAuthor{Name: author})
		}
		for _, category := range b.Metadata.Categories {
			entry.Categories = append(entry.Categories, atomCategory{Term: category})
		}
		if b.Metadata.ISBN10 != "" {
			entry.Identifier = "urn:isbn:" + b.Metadata.ISBN10
		}
		if b.Metadata.Series != "" {
			entry.Meta = append(entry.Meta, atomMeta{Property: "belongs-to-collection", ID: "series", Value: b.Metadata.Series})
			if b.Metadata.SeriesNumber != nil {
				entry.Meta = append(entry.Meta, atomMeta{Property: "group-position", Refines: "#series", Value: strconv.FormatFloat(*b.Metadata.SeriesNumber, 'f', -1, 64)})
			}
		}
		entry.Links = []atomLink{{Rel: "http://opds-spec.org/acquisition", Href: fmt.Sprintf("%s/books/%d/epub", a.Config.PublicURL, b.ID), Type: "application/epub+zip", Title: "EPUB"}}
		cover := b.Metadata.CoverUpdated
		if cover == nil {
			cover = b.Metadata.AudioCoverUpdated
		}
		if cover != nil {
			for _, image := range []struct{ rel, path string }{{"http://opds-spec.org/image", "cover"}, {"http://opds-spec.org/image/thumbnail", "thumbnail"}} {
				entry.Links = append(entry.Links, atomLink{Rel: image.rel, Href: fmt.Sprintf("%s/books/%d/%s?v=%s", a.Config.PublicURL, b.ID, image.path, url.QueryEscape(cover.UTC().Format(time.RFC3339Nano))), Type: "image/jpeg"})
			}
		}
		f.Entries = append(f.Entries, entry)
	}
	if path == "/opds/surprise" {
		total, start := int64(len(f.Entries)), 1
		f.Total, f.Start, f.Size = &total, &start, &q.size
	}
	return f, nil
}

func (a *Server) navigationFeed(ctx context.Context, s store.Session, path string, q opdsQuery) (atomFeed, error) {
	title, scope := "Authors", "author"
	switch path {
	case "/opds/series":
		title, scope = "Series", "series"
	case "/opds/libraries":
		title, scope = "Libraries", "libraryId"
	case "/opds/shelves":
		title, scope = "Shelves", "shelfId"
	case "/opds/magic-shelves":
		title, scope = "Magic Shelves", "magicShelfId"
	}
	var books []catalogBook
	var err error
	if scope != "magicShelfId" {
		books, err = a.catalogBooks(ctx, s)
		if err != nil {
			return atomFeed{}, err
		}
	}
	// Check visibility after any multi-page refresh, including one we waited for.
	visible, err := a.catalogIDs(ctx, s, opdsQuery{})
	if err != nil {
		return atomFeed{}, err
	}
	type item struct {
		name, value string
		count       int64
	}
	groups := map[string]item{}
	for _, b := range books {
		if !visible[b.id] {
			continue
		}
		values := []string{}
		switch scope {
		case "author":
			values = b.authors
		case "series":
			if b.series != "" {
				values = []string{b.series}
			}
		case "libraryId":
			values = []string{strconv.FormatInt(b.library, 10)}
		case "shelfId":
			for _, id := range b.shelves {
				values = append(values, strconv.FormatInt(id, 10))
			}
		}
		seen := map[string]bool{}
		for _, value := range values {
			// Author and series facets match case-insensitively in Grimmory.
			// Keep the first visible spelling for display and count each book once.
			value = strings.TrimSpace(value)
			key := strings.ToLower(value)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			group := groups[key]
			if group.count == 0 {
				group.name, group.value = value, value
			}
			group.count++
			groups[key] = group
		}
	}
	items := []item{}
	if strings.HasSuffix(scope, "Id") {
		collections, err := a.collections(ctx, s, scope)
		if err != nil {
			return atomFeed{}, err
		}
		for _, c := range collections {
			value := strconv.FormatInt(c.ID, 10)
			count := groups[value].count
			if scope == "magicShelfId" {
				ids, e := a.catalogIDs(ctx, s, opdsQuery{scope: scope, value: value})
				if e != nil {
					return atomFeed{}, e
				}
				for id := range ids {
					if visible[id] {
						count++
					}
				}
			}
			if count > 0 {
				items = append(items, item{c.Name, value, count})
			}
		}
	} else {
		for _, group := range groups {
			items = append(items, group)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		left, right := strings.ToLower(items[i].name), strings.ToLower(items[j].name)
		if left != right {
			return left < right
		}
		return items[i].value < items[j].value
	})
	f := a.feed(path, title, navigationType, q)
	a.pagination(&f, path, navigationType, q, int64(len(items)))
	start := q.page * q.size
	if start > len(items) {
		start = len(items)
	}
	end := min(start+q.size, len(items))
	for _, item := range items[start:end] {
		values := url.Values{scope: {item.value}}
		f.Entries = append(f.Entries, atomEntry{ID: f.ID + ":" + url.PathEscape(item.value), Title: item.name, Updated: f.Updated, Content: fmt.Sprintf("%d EPUB books", item.count), Links: []atomLink{{Rel: "subsection", Href: a.Config.PublicURL + "/opds/catalog?" + values.Encode(), Type: atomType}}})
	}
	return f, nil
}
