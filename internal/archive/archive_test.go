package archive

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type record struct {
	ID   int    `json:"id"`
	Text string `json:"text,omitempty"`
}

func openLog(t *testing.T, content string) *Log[record] {
	t.Helper()
	dir := t.TempDir()
	if content != "" {
		if err := os.WriteFile(filepath.Join(dir, fileName), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := NewLog[record](dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func ids(t *testing.T, l *Log[record]) []int {
	t.Helper()
	records, err := l.List(0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	out := []int{}
	for _, r := range records {
		out = append(out, r.ID)
	}
	return out
}

func TestReadsRecordsOfAnySize(t *testing.T) {
	l := openLog(t, "")
	big := strings.Repeat("x", 6<<20)
	for _, r := range []record{{ID: 1}, {ID: 2, Text: big}, {ID: 3}} {
		if err := l.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	if got := ids(t, l); !reflect.DeepEqual(got, []int{3, 2, 1}) {
		t.Errorf("records = %v, want 3, 2 and 1", got)
	}
	found, ok, err := l.Find(func(r *record) bool { return r.ID == 2 })
	if err != nil || !ok || found.Text != big {
		t.Errorf("Find = %v, %v, want the whole big record", ok, err)
	}
}

func TestSkipsDamagedLines(t *testing.T) {
	l := openLog(t, "{\"id\":1}\n{\"id\":2,\"te\n\x00\x00\x00\n\n{\"id\":3}\n{\"id\":4,\"tex")
	if got := ids(t, l); !reflect.DeepEqual(got, []int{3, 1}) {
		t.Errorf("records = %v, want 3 and 1", got)
	}
	if err := l.Append(record{ID: 5}); err != nil {
		t.Fatal(err)
	}
	if got := ids(t, l); !reflect.DeepEqual(got, []int{5, 3, 1}) {
		t.Errorf("records after a torn last line = %v, want 5, 3 and 1", got)
	}

	for id, want := range map[int][]int{1: {2, 3, 6}, 3: {6}, 5: {}, 9: {2, 3, 6}} {
		_, found, damaged, err := l.FindDamaged(func(r *record) bool { return r.ID == id })
		if err != nil || found != (id != 9) {
			t.Fatalf("FindDamaged %d = %v, %v", id, found, err)
		}
		lines := []int{}
		for _, d := range damaged {
			lines = append(lines, d.Line)
		}
		if !reflect.DeepEqual(lines, want) {
			t.Errorf("damaged lines after record %d = %v, want %v", id, lines, want)
		}
	}
}

func TestAppendCompletesAnUnendedRecord(t *testing.T) {
	l := openLog(t, `{"id":1}`)
	if err := l.Append(record{ID: 2}); err != nil {
		t.Fatal(err)
	}
	if got := ids(t, l); !reflect.DeepEqual(got, []int{2, 1}) {
		t.Errorf("records = %v, want 2 and 1", got)
	}
}
