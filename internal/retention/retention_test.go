package retention

import (
	"reflect"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/docker"
)

var now = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return now.Add(-d) }

func TestTagsToPrune(t *testing.T) {
	h := time.Hour
	tests := []struct {
		name string
		in   []Tag
		keep int
		want []string
	}{
		{"empty", nil, 3, nil},
		{"fewer than keep", []Tag{{"qs-a", ago(h)}}, 3, nil},
		{"exactly keep", []Tag{{"qs-a", ago(h)}, {"qs-b", ago(2 * h)}}, 2, nil},
		{"drops oldest", []Tag{{"qs-a", ago(3 * h)}, {"qs-b", ago(h)}, {"qs-c", ago(2 * h)}, {"qs-d", ago(4 * h)}}, 2, []string{"qs-a", "qs-d"}},
		{"input order irrelevant", []Tag{{"qs-d", ago(4 * h)}, {"qs-b", ago(h)}, {"qs-a", ago(3 * h)}, {"qs-c", ago(2 * h)}}, 2, []string{"qs-a", "qs-d"}},
		{"zero time is oldest", []Tag{{"qs-z", time.Time{}}, {"qs-a", ago(h)}, {"qs-b", ago(2 * h)}}, 2, []string{"qs-z"}},
		{"ties broken by name", []Tag{{"qs-a", ago(h)}, {"qs-b", ago(h)}, {"qs-c", ago(h)}}, 1, []string{"qs-b", "qs-a"}},
		{"keep zero removes all", []Tag{{"qs-a", ago(h)}, {"qs-b", ago(2 * h)}}, 0, []string{"qs-a", "qs-b"}},
		{"negative keep as zero", []Tag{{"qs-a", ago(h)}}, -1, []string{"qs-a"}},
		{"keep one", []Tag{{"qs-a", ago(h)}, {"qs-b", ago(2 * h)}}, 1, []string{"qs-b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orig := append([]Tag(nil), tc.in...)
			got := TagsToPrune(tc.in, tc.keep)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
			if !reflect.DeepEqual(tc.in, orig) {
				t.Fatal("input was modified")
			}
		})
	}
}

func TestHasQSTag(t *testing.T) {
	tests := []struct {
		tags []string
		want bool
	}{
		{nil, false},
		{[]string{"app:latest"}, false},
		{[]string{"app:latest", "app:qs-abc"}, true},
		{[]string{"registry:5000/app:qs-1"}, true},
		{[]string{"registry:5000/qs-app"}, false}, // port, no tag
		{[]string{"registry:5000/app:1.0"}, false},
		{[]string{"app:xqs-1"}, false},
		{[]string{"app"}, false},
	}
	for _, tc := range tests {
		if got := HasQSTag(tc.tags); got != tc.want {
			t.Errorf("HasQSTag(%v) = %v, want %v", tc.tags, got, tc.want)
		}
	}
}

func TestImagesToPrune(t *testing.T) {
	day := 24 * time.Hour
	img := func(id string, tags []string, tagged time.Time) docker.Image {
		return docker.Image{ID: id, RepoTags: tags, LastTagTime: tagged}
	}
	images := []docker.Image{
		img("in-use", nil, ago(10*day)),
		img("qs-tagged", []string{"app:qs-1", "app:latest"}, ago(10*day)),
		img("recent", []string{"app:latest"}, ago(time.Hour)),
		img("old-tagged", []string{"nginx:1.25"}, ago(2*day)),
		img("never-tagged", nil, time.Time{}),
		img("exactly-minage", nil, ago(day)),
		img("just-over", nil, ago(day+time.Second)),
		img("future", nil, now.Add(time.Hour)),
		img("in-use-old", []string{"x:1"}, ago(30*day)),
		img("", nil, time.Time{}),
	}
	inUse := map[string]struct{}{"in-use": {}, "in-use-old": {}}
	got := ImagesToPrune(images, inUse, now, day)
	var ids []string
	for _, g := range got {
		ids = append(ids, g.ID)
	}
	want := []string{"old-tagged", "never-tagged", "just-over"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("got %v want %v", ids, want)
	}
}

func TestImagesToPruneNilInUse(t *testing.T) {
	got := ImagesToPrune([]docker.Image{{ID: "a"}}, nil, now, time.Hour)
	if len(got) != 1 {
		t.Fatal(got)
	}
	if got := ImagesToPrune(nil, nil, now, time.Hour); got != nil {
		t.Fatal(got)
	}
}
