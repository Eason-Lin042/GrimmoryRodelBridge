package grimmory

import "testing"

func TestEPUBFileSelection(t *testing.T) {
	epub := File{ID: 901, BookID: 42, Type: "EPUB", IsBook: true}
	pdf := File{ID: 902, BookID: 42, Type: "PDF", IsBook: true}
	other := File{ID: 903, BookID: 42, Type: "EPUB", IsBook: true}
	foreign := epub
	foreign.BookID = 99
	for _, tc := range []struct {
		name      string
		book      Book
		preferred int64
		want      int64
	}{
		{"mixed formats", Book{ID: 42, Primary: &epub, Alternatives: []File{pdf}}, 0, 901},
		{"non-primary EPUB", Book{ID: 42, Primary: &pdf, Alternatives: []File{other, epub}}, 0, 901},
		{"existing alternative selection", Book{ID: 42, Primary: &epub, Alternatives: []File{other}}, 903, 903},
		{"primary role changed", Book{ID: 42, Primary: &other, Alternatives: []File{epub, pdf}}, 901, 901},
		{"selected file removed", Book{ID: 42, Primary: &other}, 901, 0},
		{"foreign file", Book{ID: 42, Primary: &foreign}, 0, 0},
		{"attachment is not a format", Book{ID: 42, Primary: &pdf, Supplementary: []File{epub}}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.book.EPUBFile(tc.preferred)
			if tc.want == 0 {
				if err == nil {
					t.Fatalf("unexpected EPUB: %+v", got)
				}
				return
			}
			if err != nil || got.ID != tc.want {
				t.Fatalf("selected %+v, %v; want %d", got, err, tc.want)
			}
		})
	}
}
