package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"grimmoryrodelbridge/internal/epub"
	"grimmoryrodelbridge/internal/grimmory"
	"grimmoryrodelbridge/internal/store"
)

func (a *Server) syncURL(book, file int64, rev string) string {
	return fmt.Sprintf("%s/sync/%s/books/%d/files/%d/revisions/%s", a.Config.PublicURL, a.instance, book, file, rev)
}
func (a *Server) parseSync(raw string) (book, file int64, rev string, err error) {
	prefix := a.Config.PublicURL + "/sync/" + a.instance + "/books/"
	if !strings.HasPrefix(raw, prefix) {
		return 0, 0, "", fail("INVALID_SYNC_IDENTITY", 400)
	}
	parts := strings.Split(strings.TrimPrefix(raw, prefix), "/")
	if len(parts) != 5 || parts[1] != "files" || parts[3] != "revisions" {
		return 0, 0, "", fail("INVALID_SYNC_IDENTITY", 400)
	}
	book, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil || book <= 0 {
		return 0, 0, "", fail("INVALID_SYNC_IDENTITY", 400)
	}
	file, err = strconv.ParseInt(parts[2], 10, 64)
	if err != nil || file <= 0 {
		return 0, 0, "", fail("INVALID_SYNC_IDENTITY", 400)
	}
	rev = parts[4]
	decoded, e := hex.DecodeString(rev)
	if e != nil || len(decoded) != 32 || raw != a.syncURL(book, file, rev) {
		return 0, 0, "", fail("INVALID_SYNC_IDENTITY", 400)
	}
	return book, file, rev, nil
}
func positionHash(p any) string {
	data, _ := json.Marshal(p)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

type restoredProgress struct {
	Chapter int
	Present bool
	Hash    string
	CFI     string // Only a validated, single-chapter CFI can be preserved on save.
	Percent float64
}

// Match Grimmory's priority: a missing field falls through, an invalid selected
// position does not. Lower-priority fields can contain another format's values.
func resolveProgress(p *grimmory.Progress, book *epub.Book) (restoredProgress, error) {
	var result restoredProgress
	var key struct {
		Kind       string
		CFI        string
		Position   epub.Position
		Percentage float64
	}
	if p == nil {
		return result, nil // No cloud position; the reader's default is the start.
	}
	if p.CFI != "" {
		start, end, e := book.CFIRange(p.CFI)
		if e != nil {
			return result, fail("INVALID_PROGRESS_CFI", 409)
		}
		index, e := book.ChapterAt(start)
		endIndex, endErr := book.ChapterAt(end)
		if e != nil || endErr != nil {
			return result, fail("INVALID_PROGRESS_CFI", 409)
		}
		point := start
		key.Kind, key.CFI = "cfi", p.CFI
		result.CFI = p.CFI
		if endIndex != index {
			// Foliate viewport ranges may span chapters. A contained exact anchor
			// disambiguates the chapter, but that range must not be written back.
			point, e = book.HrefPosition(p.Href)
			if e != nil || !strings.Contains(p.Href, "#") || point.Spine != start.Spine || point.Offset < start.Offset || point.Offset > end.Offset {
				return result, fail("INVALID_PROGRESS_CFI", 409)
			}
			index, e = book.ChapterAt(point)
			if e != nil {
				return result, fail("INVALID_PROGRESS_CFI", 409)
			}
			key.Position = point
			result.CFI = ""
		}
		result.Chapter = index
		result.Percent, e = book.PositionPercent(point)
		if e != nil {
			return result, fail("INVALID_PROGRESS_CFI", 409)
		}
	} else if p.Href != "" {
		point, e := book.HrefPosition(p.Href)
		if e != nil {
			return result, fail("INVALID_PROGRESS_HREF", 409)
		}
		if p.InSection != nil {
			if math.IsNaN(*p.InSection) || math.IsInf(*p.InSection, 0) || *p.InSection < 0 || *p.InSection > 100 {
				return result, fail("INVALID_SECTION_PROGRESS", 409)
			}
			if *p.InSection > 0 {
				if strings.Contains(p.Href, "#") {
					return result, fail("AMBIGUOUS_FRAGMENT_PROGRESS", 409)
				}
				point.Offset = int(float64(book.Docs[book.Sections[point.Spine].Path].PositionSize) * (*p.InSection) / 100)
			}
		}
		result.Chapter, e = book.ChapterAt(point)
		if e != nil {
			return result, fail("INVALID_PROGRESS_POSITION", 409)
		}
		result.Percent, e = book.PositionPercent(point)
		if e != nil {
			return result, fail("INVALID_PROGRESS_POSITION", 409)
		}
		key.Kind, key.Position = "href", point
	} else if p.Percent != nil {
		index, e := book.PercentChapter(*p.Percent)
		if e != nil {
			return result, fail("INVALID_PROGRESS_PERCENT", 409)
		}
		result.Chapter, result.Percent = index, *p.Percent
		key.Kind, key.Percentage = "percentage", *p.Percent
	} else {
		return result, nil
	}
	result.Present, result.Hash = true, positionHash(key)
	return result, nil
}
func (a *Server) pause(ctx context.Context, binding store.Binding, code string) error {
	binding.State, binding.Code = "paused", code
	if e := a.DB.SaveBinding(ctx, binding); e != nil {
		return e
	}
	return fail(code, 409)
}

func progressTime(b grimmory.Book) int64 {
	if b.LastRead != nil && b.LastRead.UnixMilli() > 0 {
		return b.LastRead.UnixMilli()
	}
	return 0
}

// Adopt Grimmory's aggregate EPUB position on reads. A first save must not
// overwrite history that this device has not yet fetched through the adapter.
func (a *Server) eligibility(ctx context.Context, s store.Session, b grimmory.Book, entry *cached, adoptHistory bool) (store.Binding, *int, error) {
	f, e := b.EPUBFile(entry.FileID)
	if e != nil {
		return store.Binding{}, nil, fail("UNSUPPORTED_BOOK_FILES", 409)
	}
	bound, exists, e := a.DB.Binding(ctx, s.UserID, b.ID)
	if e != nil {
		return bound, nil, e
	}
	if !exists {
		bound = store.Binding{UserID: s.UserID, BookID: b.ID, FileID: f.ID, Revision: entry.Book.Revision, State: "new"}
	}
	if exists && (bound.FileID != f.ID || bound.Revision != entry.Book.Revision) {
		return bound, nil, a.pause(ctx, bound, "EPUB_VERSION_CHANGED")
	}
	dirty := !exists
	legacyHistory := bound.Code == "HISTORICAL_PROGRESS_UNBOUND" && bound.PositionHash == "" && bound.PositionTime == 0 && bound.LastSuccess == 0
	if bound.State == "paused" && (legacyHistory || store.RecoverablePause(bound.Code)) {
		bound.State, bound.Code = "bound", ""
		if bound.PositionHash == "" && bound.LastSuccess == 0 {
			bound.State = "new"
		}
		dirty = true
	}
	if bound.State == "paused" {
		return bound, nil, fail(bound.Code, 409)
	}
	if bound.State == "pending" {
		return bound, nil, a.pause(ctx, bound, "INCOMPLETE_BINDING_WRITE")
	}
	position, e := resolveProgress(b.EPUB, entry.Book)
	if e != nil {
		code, _ := publicError(e)
		return bound, nil, a.pause(ctx, bound, code)
	}
	if !position.Present {
		// Default to the beginning without publishing a fictitious cloud update.
		// No EPUB history remains distinct from an explicit position at chapter 0.
		if bound.State != "new" || bound.PositionHash != "" || bound.PositionTime != 0 {
			bound.State, bound.PositionHash, bound.PositionTime = "new", "", 0
			dirty = true
		}
	} else {
		if bound.State == "new" {
			if !adoptHistory {
				return bound, nil, fail("UPSTREAM_PROGRESS_AVAILABLE", 409)
			}
			bound.State = "bound"
			dirty = true
		}
		if position.Hash != bound.PositionHash {
			// lastReadTime is book-wide. It is useful as the observed update time,
			// not proof of file provenance or a strictly increasing position clock.
			bound.PositionHash, bound.PositionTime = position.Hash, progressTime(b)
			dirty = true
		}
	}
	if bound.Code != "" {
		bound.Code = ""
		dirty = true
	}
	if dirty {
		if e = a.DB.SaveBinding(ctx, bound); e != nil {
			return bound, nil, e
		}
	}
	if !position.Present {
		return bound, nil, nil
	}
	return bound, &position.Chapter, nil
}

func (a *Server) saveProgress(ctx context.Context, s store.Session, raw string, index int) (result error) {
	id, file, revision, e := a.parseSync(raw)
	if e != nil {
		return e
	}
	defer func() {
		if result != nil {
			code, _ := publicError(result)
			a.DB.RecordFailure(ctx, s.UserID, id, code)
		}
	}()
	lock := &a.bookLocks[uint64(id)%64]
	lock.Lock()
	defer lock.Unlock()
	b, e := a.book(ctx, s, id)
	if e != nil {
		return e
	}
	f, e := a.selectedEPUB(ctx, b)
	if e != nil {
		a.DB.Invalidate(ctx, id, "BOOK_FILES_CHANGED")
		return e
	}
	if f.ID != file {
		return fail("EPUB_VERSION_MISMATCH", 409)
	}
	entry, e := a.content(ctx, s, b)
	if e != nil {
		return e
	}
	defer a.cache.release(entry)
	if entry.FileID != file || entry.Book.Revision != revision {
		return fail("EPUB_VERSION_MISMATCH", 409)
	}
	if index < 0 || index >= len(entry.Book.Chapters) {
		return fail("INVALID_CHAPTER_INDEX", 400)
	}
	// Fetch permission and provenance again immediately before writing; never accept
	// a login-time file list or a cache hit as authorization.
	b, e = a.book(ctx, s, id)
	if e != nil {
		return e
	}
	if _, e = b.EPUBFile(file); e != nil {
		a.DB.Invalidate(ctx, id, "BOOK_FILES_CHANGED")
		return fail("BOOK_FILES_CHANGED", 409)
	}
	bound, _, e := a.eligibility(ctx, s, b, entry, false)
	if e != nil {
		return e
	}
	chapter := entry.Book.Chapters[index]
	write := grimmory.WriteProgress{BookID: id, File: grimmory.FileProgress{FileID: file, Href: chapter.Href, Percent: chapter.Percent}}
	current, e := resolveProgress(b.EPUB, entry.Book)
	if e != nil {
		return e
	}
	if current.CFI != "" && current.Chapter == index {
		cfi := current.CFI
		write.File.CFI = &cfi
		write.File.Percent = math.Min(99.4, current.Percent)
		if b.EPUB.TTS != "" {
			tts := b.EPUB.TTS
			write.File.TTS = &tts
		}
	}
	if math.IsNaN(write.File.Percent) || math.IsInf(write.File.Percent, 0) || write.File.Percent < 0 || write.File.Percent > 100 {
		return fail("INVALID_PROGRESS_PERCENT", 409)
	}
	previousState := bound.State
	bound.State = "pending"
	bound.Code = "WRITE_READBACK_PENDING"
	if e = a.DB.SaveBinding(ctx, bound); e != nil {
		return e
	}
	e = a.upstreamJSON(ctx, s, "POST", "/api/v1/books/progress", write, nil)
	if e != nil { // A failed/ambiguous write is not retried as a fresh enrollment.
		bound.State, bound.Code = "paused", "UPSTREAM_WRITE_UNCONFIRMED"
		a.DB.SaveBinding(ctx, bound)
		return e
	}
	readback, e := a.book(ctx, s, id)
	if e != nil {
		bound.State, bound.Code = "paused", "WRITE_READBACK_FAILED"
		a.DB.SaveBinding(ctx, bound)
		return e
	}
	if _, e = readback.EPUBFile(file); e != nil {
		return a.pause(ctx, bound, "WRITE_READBACK_MISMATCH")
	}
	resolved, e := resolveProgress(readback.EPUB, entry.Book)
	if e != nil || !resolved.Present || resolved.Chapter != index {
		return a.pause(ctx, bound, "WRITE_READBACK_MISMATCH")
	}
	// Compare the effective position on enrollment, not an accompanying shared
	// percentage. A racing Web position still must not be overwritten again.
	if previousState == "new" {
		expected := &grimmory.Progress{Href: write.File.Href, Percent: &write.File.Percent}
		if write.File.CFI != nil {
			expected.CFI = *write.File.CFI
		}
		wanted, err := resolveProgress(expected, entry.Book)
		if err != nil || resolved.Hash != wanted.Hash {
			return a.pause(ctx, bound, "INITIAL_BINDING_RACE")
		}
	}
	bound.State, bound.Code = "bound", ""
	bound.PositionHash = resolved.Hash
	bound.PositionTime = progressTime(readback)
	bound.LastSuccess = store.Now()
	return a.DB.SaveBinding(ctx, bound)
}
