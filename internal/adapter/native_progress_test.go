package adapter

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"grimmoryrodelbridge/internal/epub"
	"grimmoryrodelbridge/internal/grimmory"
	"grimmoryrodelbridge/internal/testfixture"
)

const secondChapterCFI = "epubcfi(/6/2[ref-a]!/4/4/4/1:4)"

func progressFixture(t *testing.T) *epub.Book {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.epub")
	if err := os.WriteFile(path, testfixture.EPUB("R1"), 0600); err != nil {
		t.Fatal(err)
	}
	b, err := epub.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNativeRestorePriority(t *testing.T) {
	book := progressFixture(t)
	for _, tc := range []struct {
		name     string
		progress *grimmory.Progress
		chapter  int
		present  bool
		code     string
	}{
		{"CFI ignores lower fields", &grimmory.Progress{CFI: secondChapterCFI, Href: "missing.xhtml", Percent: number(101), InSection: number(101)}, 1, true, ""},
		{"href ignores percentage", &grimmory.Progress{Href: "OPS/Text/a.xhtml#two", Percent: number(101)}, 1, true, ""},
		{"percentage only", &grimmory.Progress{Percent: number(40)}, 1, true, ""},
		{"explicit zero", &grimmory.Progress{Percent: number(0)}, 0, true, ""},
		{"missing progress", nil, 0, false, ""},
		{"empty progress", &grimmory.Progress{}, 0, false, ""},
		{"invalid CFI does not fall back", &grimmory.Progress{CFI: "invalid", Href: "OPS/Text/a.xhtml#two", Percent: number(40)}, 0, false, "INVALID_PROGRESS_CFI"},
		{"invalid href does not fall back", &grimmory.Progress{Href: "OPS/Text/a.xhtml#missing", Percent: number(40)}, 0, false, "INVALID_PROGRESS_HREF"},
		{"invalid selected percentage", &grimmory.Progress{Percent: number(101)}, 0, false, "INVALID_PROGRESS_PERCENT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveProgress(tc.progress, book)
			if tc.code != "" {
				code, _ := publicError(err)
				if code != tc.code {
					t.Fatalf("got %v, want %s", err, tc.code)
				}
				return
			}
			if err != nil || got.Chapter != tc.chapter || got.Present != tc.present {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestEffectivePositionIgnoresLowerPriorityChanges(t *testing.T) {
	book := progressFixture(t)
	p := &grimmory.Progress{CFI: secondChapterCFI, Href: "OPS/Text/a.xhtml#two", Percent: number(44.5)}
	before, err := resolveProgress(p, book)
	if err != nil {
		t.Fatal(err)
	}
	p.Href, p.Percent = "OPS/Text/b.xhtml#three", number(99)
	after, err := resolveProgress(p, book)
	if err != nil || after.Hash != before.Hash || after.Percent != before.Percent || after.CFI != secondChapterCFI {
		t.Fatalf("lower-priority values changed the effective position: %+v, %v", after, err)
	}
	if after.Percent < book.Chapters[1].StartPercent || after.Percent >= book.Chapters[2].StartPercent {
		t.Fatal("estimated percentage does not belong to the CFI's chapter", after.Percent)
	}
}

func TestSelectedEPUBSurvivesPrimaryChanges(t *testing.T) {
	for _, initial := range []int64{901, 902} {
		t.Run(map[int64]string{901: "EPUB primary", 902: "PDF primary"}[initial], func(t *testing.T) {
			r := newRig(t)
			token := r.login(t, "alice")
			r.m.primaryFile, r.m.extra, r.m.extraEPUB = initial, true, true
			feed := r.request("GET", "/opds/catalog", token, nil, nil)
			assertCode(t, feed, 200)
			if !strings.Contains(feed.Body.String(), "/books/42/epub") {
				t.Fatal("mixed-format book missing from OPDS")
			}
			identity, _ := r.acquire(t, token)
			if !strings.Contains(identity, "/files/901/") {
				t.Fatal("unexpected initial selection", identity)
			}
			r.m.primaryFile = 903
			again, _ := r.acquire(t, token)
			if again != identity {
				t.Fatal("changing the primary format changed the selected EPUB")
			}
			if last := r.m.contentPaths[len(r.m.contentPaths)-1]; last != "/api/v1/books/42/files/901/download" {
				t.Fatal("did not fetch the selected non-primary file", last)
			}
			// Reader progress remains available after download permission is removed.
			r.m.users[1].download = false
			assertCode(t, r.save(token, identity, 1), 200)
			assertCode(t, r.request("GET", "/books/42/epub", token, nil, nil), 403)
			if r.m.writes[0].File.FileID != 901 {
				t.Fatal("progress written to a different file")
			}
			r.m.removeEPUB = true // Another EPUB still exists; do not silently select it.
			feed = r.request("GET", "/opds/catalog", token, nil, nil)
			assertCode(t, feed, 200)
			if !strings.Contains(feed.Body.String(), "/books/42/epub") {
				t.Fatal("sync pause incorrectly removed a book that still has EPUB")
			}
			assertCode(t, r.save(token, identity, 0), 409)
			if len(r.m.writes) != 1 {
				t.Fatal("removed selection was replaced during a save")
			}
		})
	}
}

func TestPrimarySwitchDuringContentFetch(t *testing.T) {
	r := newRig(t)
	token := r.login(t, "alice")
	r.m.switchOnContent = 902
	response := r.request("GET", "/books/42/epub", token, nil, nil)
	assertCode(t, response, 409)
	if !strings.Contains(response.Body.String(), "BOOK_FILES_CHANGED") {
		t.Fatal("ambiguous main-content bytes were parsed or accepted", response.Body.String())
	}
	if _, exists, err := r.a.DB.Revision(context.Background(), 42); err != nil || exists {
		t.Fatal("ambiguous bytes became the EPUB revision", err)
	}
	identity, _ := r.acquire(t, token)
	if !strings.Contains(identity, "/files/901/") {
		t.Fatal(identity)
	}
}

func TestBooksWithoutEPUBRemainExcluded(t *testing.T) {
	r := newRig(t)
	token := r.login(t, "alice")
	r.m.primaryFile, r.m.removeEPUB = 902, true
	feed := r.request("GET", "/opds/catalog", token, nil, nil)
	assertCode(t, feed, 200)
	if strings.Contains(feed.Body.String(), "/books/42/epub") {
		t.Fatal("PDF-only book was advertised as a synchronizable EPUB")
	}
	assertCode(t, r.request("GET", "/books/42/epub", token, nil, nil), 409)
	if len(r.m.contentPaths) != 0 || len(r.m.writes) != 0 {
		t.Fatal("unsupported book fetched or wrote content")
	}
}

func TestFailedEPUBBuildDoesNotFixSelection(t *testing.T) {
	r := newRig(t)
	token := r.login(t, "alice")
	r.m.content = []byte("not an EPUB")
	assertCode(t, r.request("GET", "/books/42/epub", token, nil, nil), 422)
	if _, exists, err := r.a.DB.Revision(context.Background(), 42); err != nil || exists {
		t.Fatal("failed acquisition fixed the EPUB selection", err)
	}
	r.m.primaryFile, r.m.content = 903, testfixture.EPUB("R1")
	identity, _ := r.acquire(t, token)
	if !strings.Contains(identity, "/files/903/") {
		t.Fatal("first valid acquisition did not prefer the current primary EPUB", identity)
	}
}

func TestNativeRestorationWithOtherFormats(t *testing.T) {
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		progress *grimmory.Progress
		stamp    *time.Time
		missing  bool
	}{
		{"CFI with conflicting lower fields", &grimmory.Progress{CFI: secondChapterCFI, Href: "OPS/Text/b.xhtml#three", Percent: number(101)}, &stamp, false},
		{"href with invalid percentage", &grimmory.Progress{Href: "OPS/Text/a.xhtml#two", Percent: number(101)}, &stamp, false},
		{"percentage only", &grimmory.Progress{Percent: number(40)}, &stamp, false},
		{"PDF history without EPUB history", nil, &stamp, true},
		{"position without timestamp", &grimmory.Progress{Href: "OPS/Text/a.xhtml#two"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			token := r.login(t, "alice")
			r.m.extra = true
			r.m.users[1].progress, r.m.users[1].last, r.m.users[1].pdf = tc.progress, tc.stamp, json.RawMessage(`{"page":50}`)
			before := positionHash(tc.progress)
			identity, download := r.acquire(t, token)
			if code := download.Header().Get("X-Adapter-Sync-Status"); code != "" {
				t.Fatal(code)
			}
			response := r.request("GET", "/reader3/getShelfBook?url="+url.QueryEscape(identity), token, nil, nil)
			assertCode(t, response, 200)
			var result struct{ Data map[string]any }
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if tc.missing {
				if strings.Contains(response.Body.String(), "durChapter") {
					t.Fatal("default start became a fabricated cloud update")
				}
			} else if result.Data["durChapterIndex"] != float64(1) {
				t.Fatal(response.Body.String())
			}
			if tc.stamp == nil {
				if _, exists := result.Data["durChapterTime"]; exists {
					t.Fatal("invented reading time", response.Body.String())
				}
			}
			if len(r.m.writes) != 0 || positionHash(r.m.users[1].progress) != before {
				t.Fatal("restore changed upstream progress")
			}
			assertCode(t, r.save(token, identity, 0), 200)
		})
	}
}

func TestPDFPercentageChangesDoNotReplaceEPUBPosition(t *testing.T) {
	r := newRig(t)
	token := r.login(t, "alice")
	stamp := r.m.clock
	r.m.extra = true
	r.m.users[1].progress = &grimmory.Progress{CFI: secondChapterCFI, Href: "OPS/Text/a.xhtml#two", Percent: number(44.5)}
	r.m.users[1].last = &stamp
	identity, _ := r.acquire(t, token)
	path := "/reader3/getShelfBook?url=" + url.QueryEscape(identity)
	r.m.users[1].progress.Percent = number(99)
	r.m.users[1].pdf = json.RawMessage(`{"page":99,"percentage":99}`)
	later := stamp.Add(time.Minute)
	r.m.users[1].last = &later
	assertReaderProgress(t, r.request("GET", path, token, nil, nil), 1, stamp)
	assertCode(t, r.save(token, identity, 1), 200)
	write := r.m.writes[len(r.m.writes)-1].File
	if write.CFI == nil || *write.CFI != secondChapterCFI || write.Percent <= 0 || write.Percent >= 75 {
		t.Fatal("save copied the shared percentage or lost the CFI", write)
	}
}

func TestPositionChangesWithoutANewerTimestamp(t *testing.T) {
	r := newRig(t)
	token := r.login(t, "alice")
	stamp := r.m.clock
	r.m.users[1].progress, r.m.users[1].last = &grimmory.Progress{Href: "OPS/Text/a.xhtml#two"}, &stamp
	identity, _ := r.acquire(t, token)
	path := "/reader3/getShelfBook?url=" + url.QueryEscape(identity)
	r.m.users[1].progress = &grimmory.Progress{Href: "OPS/Text/b.xhtml#three"}
	assertReaderProgress(t, r.request("GET", path, token, nil, nil), 2, stamp)
	r.m.users[1].progress, r.m.users[1].last = &grimmory.Progress{Href: "OPS/Text/a.xhtml#one"}, nil
	response := r.request("GET", path, token, nil, nil)
	assertCode(t, response, 200)
	if !strings.Contains(response.Body.String(), `"durChapterIndex":0`) || strings.Contains(response.Body.String(), "durChapterTime") {
		t.Fatal("timestamp-less position was rejected or given a fabricated time", response.Body.String())
	}
	if len(r.m.writes) != 0 {
		t.Fatal("position observation wrote upstream")
	}
}

func TestSharedPercentageDifferenceIsNotAnInitialWriteRace(t *testing.T) {
	r := newRig(t)
	token := r.login(t, "alice")
	identity, _ := r.acquire(t, token)
	r.m.percentShift = 20
	assertCode(t, r.save(token, identity, 1), 200)
	bound, _, err := r.a.DB.Binding(context.Background(), 1, 42)
	if err != nil || bound.State != "bound" || bound.Code != "" {
		t.Fatalf("shared percentage paused a confirmed position: %+v, %v", bound, err)
	}
}

func TestFileChangesDoNotUnlockUncertainWrites(t *testing.T) {
	for _, state := range []string{"paused", "pending"} {
		t.Run(state, func(t *testing.T) {
			r := newRig(t)
			token := r.login(t, "alice")
			identity, _ := r.acquire(t, token)
			bound, _, err := r.a.DB.Binding(context.Background(), 1, 42)
			if err != nil {
				t.Fatal(err)
			}
			bound.State, bound.Code = state, "UPSTREAM_WRITE_UNCONFIRMED"
			if err = r.a.DB.SaveBinding(context.Background(), bound); err != nil {
				t.Fatal(err)
			}
			r.m.removeEPUB, r.m.primaryFile = true, 902
			assertCode(t, r.save(token, identity, 1), 409)
			r.m.removeEPUB = false
			assertCode(t, r.request("GET", "/reader3/getShelfBook?url="+url.QueryEscape(identity), token, nil, nil), 409)
			assertCode(t, r.save(token, identity, 1), 409)
			if len(r.m.writes) != 0 {
				t.Fatal("temporary file removal unlocked an uncertain write")
			}
		})
	}
}

func TestObservedVersionChangeUpgradesRecoverablePauses(t *testing.T) {
	r := newRig(t)
	alice, bob := r.login(t, "alice"), r.login(t, "bob")
	identity, _ := r.acquire(t, alice)
	bound, _, err := r.a.DB.Binding(context.Background(), 1, 42)
	if err != nil {
		t.Fatal(err)
	}
	bound.State, bound.Code = "paused", "BOOK_FILES_CHANGED"
	if err = r.a.DB.SaveBinding(context.Background(), bound); err != nil {
		t.Fatal(err)
	}
	// A different user observes new bytes and then the original file reappears.
	r.m.content = testfixture.EPUB("R2")
	r.acquire(t, bob)
	r.m.content = testfixture.EPUB("R1")
	r.acquire(t, bob)
	response := r.request("GET", "/reader3/getShelfBook?url="+url.QueryEscape(identity), alice, nil, nil)
	assertCode(t, response, 409)
	if !strings.Contains(response.Body.String(), "EPUB_VERSION_CHANGED") {
		t.Fatal("an observed version change was forgotten", response.Body.String())
	}
	assertCode(t, r.save(alice, identity, 1), 409)
	if len(r.m.writes) != 0 {
		t.Fatal("restoring original bytes unlocked a version pause")
	}
}
