package mind

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNextLife(t *testing.T) {
	now := time.Date(2027, 1, 2, 23, 30, 0, 0, time.FixedZone("CST", 8*3600))
	day := Routine{Start: "12:00", End: "00:00", Minutes: 120}
	for _, test := range []struct{ next, want time.Time }{
		{time.Time{}, now.Add(12*time.Hour + 30*time.Minute)},
		{now.Add(-time.Minute), now.Add(12*time.Hour + 30*time.Minute)},
		{now.Add(72 * time.Hour), now.Add(72 * time.Hour)},
	} {
		day.Next = test.next
		if got, err := NextLife(day, now); err != nil || !got.Equal(test.want) {
			t.Fatal(got, err)
		}
	}
	night := Routine{Start: "23:00", End: "02:00", Minutes: 60}
	if got, err := NextLife(night, now); err != nil || !got.Equal(now.Add(30*time.Minute)) {
		t.Fatal(got, err)
	}
}

func TestProposalIsSeparateFromOwnerMessage(t *testing.T) {
	for _, first := range []bool{true, false} {
		in := inbox()
		propose := func() { in.Push(message{Outgoing: "要我修改吗"}) }
		if first {
			propose()
		}
		in.Text(1, "本人", "可以")
		if !first {
			propose()
		}
		<-in.Ready
		batch := in.Take(nil)
		if len(batch) != 1 || (batch[0].Outgoing != "") != first {
			t.Fatal(batch)
		}
		<-in.Ready
		if merged := in.Take(batch); len(merged) != 0 {
			t.Fatal(merged)
		}
		<-in.Ready
		if rest := in.Take(nil); len(rest) != 1 || (rest[0].Outgoing != "") == first {
			t.Fatal(rest)
		}
	}
}

func TestSkipInvalidNote(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "life"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../private", filepath.Join(home, "life/self.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "private"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if s := personalContext(home, ""); s != "" {
		t.Fatal(s)
	}
}
