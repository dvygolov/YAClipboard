package store

import (
	"fmt"
	"path/filepath"
	"testing"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestCapKeepsNewest(t *testing.T) {
	s := openTest(t)
	for i := 0; i < MaxItems+25; i++ {
		if _, err := s.Add(&Item{Kind: "text", Text: fmt.Sprintf("item %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != MaxItems {
		t.Fatalf("got %d rows, want %d", len(list), MaxItems)
	}
	if list[0].Text != fmt.Sprintf("item %d", MaxItems+24) {
		t.Fatalf("newest row is %q", list[0].Text)
	}
	for i := 0; i < 25; i++ {
		want := fmt.Sprintf("item %d", i)
		for _, m := range list {
			if m.Text == want {
				t.Fatalf("old row %q survived", want)
			}
		}
	}
}

func TestDedupeMovesToTop(t *testing.T) {
	s := openTest(t)
	for _, v := range []string{"alpha", "beta", "gamma"} {
		if _, err := s.Add(&Item{Kind: "text", Text: v}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Add(&Item{Kind: "text", Text: "alpha"}); err != nil {
		t.Fatal(err)
	}
	list, _ := s.List()
	if len(list) != 3 {
		t.Fatalf("got %d rows, want 3", len(list))
	}
	if list[0].Text != "alpha" {
		t.Fatalf("top row is %q, want alpha", list[0].Text)
	}
}

func TestPinnedSurvivesCapAndClear(t *testing.T) {
	s := openTest(t)
	old, err := s.Add(&Item{Kind: "text", Text: "keep me"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPinned(old, true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxItems+10; i++ {
		if _, err := s.Add(&Item{Kind: "text", Text: fmt.Sprintf("filler %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := s.List()
	if list[0].ID != old || !list[0].Pinned {
		t.Fatalf("pinned row is not first: %+v", list[0])
	}
	if len(list) != MaxItems+1 {
		t.Fatalf("got %d rows, want %d", len(list), MaxItems+1)
	}
	if err := s.Clear(true); err != nil {
		t.Fatal(err)
	}
	list, _ = s.List()
	if len(list) != 1 || list[0].ID != old {
		t.Fatalf("clear removed the pinned row: %+v", list)
	}
}

func TestBlobsRoundTrip(t *testing.T) {
	s := openTest(t)
	it := &Item{Kind: "image", Image: []byte{1, 2, 3, 4}, Width: 10, Height: 20}
	id, err := s.Add(it)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Image) != string(it.Image) || got.Width != 10 || got.Height != 20 {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	list, _ := s.List()
	if list[0].ImageSize != 4 {
		t.Fatalf("image size %d, want 4", list[0].ImageSize)
	}
}
