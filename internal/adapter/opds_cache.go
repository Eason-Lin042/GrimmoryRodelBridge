package adapter

import (
	"context"
	"sync"
	"time"

	"grimmoryrodelbridge/internal/store"
)

const catalogCacheLimit int64 = 64 << 20
const catalogCacheTTL = 30 * time.Second

// Only navigation projections are cached. Tokens, progress, descriptions and
// download decisions are deliberately excluded; current visibility is intersected
// on every navigation request, including cache hits.
type catalogBook struct {
	id, library int64
	authors     []string
	series      string
	shelves     []int64
}
type catalogSnapshot struct {
	books         []catalogBook
	expires, used time.Time
	bytes         int64
}
type catalogCache struct {
	mu       sync.Mutex
	entries  map[int64]*catalogSnapshot
	building map[int64]*catalogBuild
	bytes    int64
}
type catalogBuild struct {
	done  chan struct{}
	books []catalogBook
	err   error
	retry bool
}

func (a *Server) catalogBooks(ctx context.Context, s store.Session) ([]catalogBook, error) {
	c := &a.catalog
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.entries == nil {
			c.entries = map[int64]*catalogSnapshot{}
			c.building = map[int64]*catalogBuild{}
		}
		now := time.Now()
		if entry := c.entries[s.UserID]; entry != nil && now.Before(entry.expires) {
			entry.used = now
			books := entry.books
			c.mu.Unlock()
			return books, nil
		}
		if pending := c.building[s.UserID]; pending != nil {
			c.mu.Unlock()
			select {
			case <-pending.done:
				if pending.retry {
					continue
				}
				return pending.books, pending.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		pending := &catalogBuild{done: make(chan struct{})}
		c.building[s.UserID] = pending
		c.mu.Unlock()
		// Earlier pages age while later pages are fetched.
		expires := now.Add(catalogCacheTTL)
		books, weight, err := a.fetchCatalogBooks(ctx, s)
		c.mu.Lock()
		if err == nil {
			if old := c.entries[s.UserID]; old != nil {
				c.bytes -= old.bytes
				delete(c.entries, s.UserID)
			}
			now = time.Now()
			if weight <= catalogCacheLimit && now.Before(expires) {
				for c.bytes+weight > catalogCacheLimit {
					var victim int64
					var oldest *catalogSnapshot
					for user, entry := range c.entries {
						if oldest == nil || entry.used.Before(oldest.used) {
							victim, oldest = user, entry
						}
					}
					c.bytes -= oldest.bytes
					delete(c.entries, victim)
				}
				c.entries[s.UserID] = &catalogSnapshot{books: books, bytes: weight, used: now, expires: expires}
				c.bytes += weight
			}
		}
		delete(c.building, s.UserID)
		pending.books, pending.err = books, err
		// A disconnected caller must not fail other devices waiting on this build.
		pending.retry = err != nil && ctx.Err() != nil
		close(pending.done)
		c.mu.Unlock()
		return books, err
	}
}
func (a *Server) fetchCatalogBooks(ctx context.Context, s store.Session) ([]catalogBook, int64, error) {
	books := []catalogBook{}
	seen := map[int64]bool{}
	weight := int64(0)
	for page := 0; ; page++ {
		p, err := a.catalogPage(ctx, s, opdsQuery{page: page, size: 100}, "")
		if err != nil {
			return nil, 0, err
		}
		for _, b := range p.Content {
			if _, err := b.EPUBFile(0); err != nil || seen[b.ID] {
				continue
			}
			seen[b.ID] = true
			entry := catalogBook{id: b.ID, library: b.LibraryID, authors: b.Metadata.Authors, series: b.Metadata.Series}
			for _, shelf := range b.Shelves {
				if shelf.UserID == s.UserID {
					entry.shelves = append(entry.shelves, shelf.ID)
				}
			}
			// Conservative allocation estimate, including slice/map overhead.
			weight += 256 + int64(len(entry.series)) + int64(len(entry.shelves))*16
			for _, author := range entry.authors {
				weight += int64(len(author)) + 32
			}
			books = append(books, entry)
		}
		if page+1 >= p.Page.TotalPages {
			break
		}
	}
	return books, weight, nil
}
