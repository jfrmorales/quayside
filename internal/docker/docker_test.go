package docker

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/execx"
)

var ctx = context.Background()

func step(stdout string, argv ...string) execx.Step { return execx.Step{Argv: argv, Stdout: stdout} }

func TestTagAndRemove(t *testing.T) {
	f := execx.NewFake(t,
		step("", "docker", "tag", "app:latest", "app:qs-abc"),
		step("", "docker", "image", "rm", "--force", "sha256:1"),
		step("", "docker", "container", "rm", "old"),
	)
	e := NewCLI(f)
	if err := e.Tag(ctx, "app:latest", "app:qs-abc"); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveImage(ctx, "sha256:1"); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveContainer(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	f.AssertDone()
}

func TestImageExists(t *testing.T) {
	f := execx.NewFake(t,
		step("sha256:1\n", "docker", "image", "inspect", "--format", "{{.Id}}", "a:1"),
		execx.Step{Argv: []string{"docker", "image", "inspect", "--format", "{{.Id}}", "a:2"}, ExitCode: 1, Stderr: "Error response from daemon: No such image: a:2"},
		execx.Step{Argv: []string{"docker", "image", "inspect", "--format", "{{.Id}}", "a:3"}, ExitCode: 1, Stderr: "Cannot connect to the Docker daemon"},
	)
	e := NewCLI(f)
	if ok, err := e.ImageExists(ctx, "a:1"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := e.ImageExists(ctx, "a:2"); ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := e.ImageExists(ctx, "a:3"); err == nil {
		t.Fatal("want error")
	}
}

func TestListImages(t *testing.T) {
	inspect := `[
 {"Id":"sha256:aaa","RepoTags":["app:qs-1","app:latest"],"RepoDigests":[],"Size":100,"Metadata":{"LastTagTime":"2026-12-09T10:00:00.123456789Z"}},
 {"Id":"sha256:bbb","RepoTags":[],"RepoDigests":["nginx@sha256:9"],"Size":200,"Metadata":{"LastTagTime":"0001-01-01T00:00:00Z"}},
 {"Id":"sha256:ccc","RepoTags":null,"RepoDigests":null,"Size":3,"Metadata":{"LastTagTime":""}}
]`
	f := execx.NewFake(t,
		step("sha256:aaa\nsha256:aaa\nsha256:bbb\nsha256:ccc\n", "docker", "image", "ls", "--all", "--no-trunc", "--format", "{{.ID}}"),
		step(inspect, "docker", "image", "inspect", "sha256:aaa", "sha256:bbb", "sha256:ccc"),
	)
	imgs, err := NewCLI(f).ListImages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.AssertDone()
	if len(imgs) != 3 {
		t.Fatalf("got %d", len(imgs))
	}
	want := time.Date(2026, 12, 9, 10, 0, 0, 123456789, time.UTC)
	if !imgs[0].LastTagTime.Equal(want) || imgs[0].Size != 100 || !reflect.DeepEqual(imgs[0].RepoTags, []string{"app:qs-1", "app:latest"}) {
		t.Fatalf("%+v", imgs[0])
	}
	if !imgs[1].LastTagTime.IsZero() || !imgs[2].LastTagTime.IsZero() {
		t.Fatalf("zero times expected: %+v %+v", imgs[1], imgs[2])
	}
	if imgs[1].RepoDigests[0] != "nginx@sha256:9" {
		t.Fatalf("%+v", imgs[1])
	}
}

func TestListImagesSkipsMissingOne(t *testing.T) {
	f := execx.NewFake(t,
		step("sha256:a\nsha256:b\n", "docker", "image", "ls", "--all", "--no-trunc", "--format", "{{.ID}}"),
		execx.Step{Argv: []string{"docker", "image", "inspect", "sha256:a", "sha256:b"}, ExitCode: 1, Stderr: "Error: No such image: sha256:b"},
		step(`[{"Id":"sha256:a","Metadata":{}}]`, "docker", "image", "inspect", "sha256:a"),
		execx.Step{Argv: []string{"docker", "image", "inspect", "sha256:b"}, ExitCode: 1, Stderr: "Error: No such image: sha256:b"},
	)
	imgs, err := NewCLI(f).ListImages(ctx)
	if err != nil || len(imgs) != 1 || imgs[0].ID != "sha256:a" {
		t.Fatalf("%v %+v", err, imgs)
	}
	f.AssertDone()
}

func TestListImagesBadTime(t *testing.T) {
	f := execx.NewFake(t,
		step("sha256:a\n", "docker", "image", "ls", "--all", "--no-trunc", "--format", "{{.ID}}"),
		step(`[{"Id":"sha256:a","Metadata":{"LastTagTime":"yesterday"}}]`, "docker", "image", "inspect", "sha256:a"),
	)
	if _, err := NewCLI(f).ListImages(ctx); err == nil {
		t.Fatal("want error: an unparseable time must not count as old")
	}
}

func TestContainersUsingImages(t *testing.T) {
	f := execx.NewFake(t,
		step("c1\nc2\nc3\n", "docker", "ps", "--all", "--no-trunc", "--format", "{{.ID}}"),
		step("sha256:a\nsha256:b\nsha256:a\n", "docker", "container", "inspect", "--format", "{{.Image}}", "c1", "c2", "c3"),
	)
	set, err := NewCLI(f).ContainersUsingImages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(set) != 2 {
		t.Fatalf("%v", set)
	}
	if _, ok := set["sha256:b"]; !ok {
		t.Fatal("missing b")
	}
	f.AssertDone()
}

func TestContainersUsingImagesNone(t *testing.T) {
	f := execx.NewFake(t, step("", "docker", "ps", "--all", "--no-trunc", "--format", "{{.ID}}"))
	set, err := NewCLI(f).ContainersUsingImages(ctx)
	if err != nil || len(set) != 0 {
		t.Fatal(err, set)
	}
	f.AssertDone()
}

func TestBuilders(t *testing.T) {
	tests := []struct {
		name, out string
		want      []string
	}{
		{"ndjson", `{"Name":"default","Driver":"docker","Nodes":[{"Name":"default"}]}` + "\n" + `{"Name":"mybuilder","Driver":"docker-container"}` + "\n", []string{"default", "mybuilder"}},
		{"array", `[{"Name":"default"},{"Name":"b2"}]`, []string{"default", "b2"}},
		{"concatenated", `{"Name":"a"}{"Name":"b"}`, []string{"a", "b"}},
		{"duplicates and empty names", `{"Name":"a"}` + "\n" + `{"Name":""}` + "\n" + `{"Name":"a"}`, []string{"a"}},
		{"empty", ``, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := execx.NewFake(t, step(tc.out, "docker", "buildx", "ls", "--format", "json"))
			got, err := NewCLI(f).Builders(ctx)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v err %v", got, err)
			}
		})
	}
	f := execx.NewFake(t, step("{nope", "docker", "buildx", "ls", "--format", "json"))
	if _, err := NewCLI(f).Builders(ctx); err == nil {
		t.Fatal("want parse error")
	}
}

func TestBuildxPrune(t *testing.T) {
	f := execx.NewFake(t, step("", "docker", "buildx", "prune", "--builder", "b1", "--keep-storage", "10GB", "--force"))
	e := NewCLI(f)
	if err := e.BuildxPrune(ctx, "b1", "10GB"); err != nil {
		t.Fatal(err)
	}
	f.AssertDone()
	if err := e.BuildxPrune(ctx, "", "10GB"); err == nil {
		t.Fatal("want error")
	}
	if err := e.BuildxPrune(ctx, "b1", ""); err == nil {
		t.Fatal("want error")
	}
}

func TestContainerState(t *testing.T) {
	f := execx.NewFake(t,
		step("exited\n", "docker", "container", "inspect", "--format", "{{.State.Status}}", "x"),
		execx.Step{Argv: []string{"docker", "container", "inspect", "--format", "{{.State.Status}}", "y"}, ExitCode: 1, Stderr: "Error: No such container: y"},
	)
	e := NewCLI(f)
	if s, ok, err := e.ContainerState(ctx, "x"); s != "exited" || !ok || err != nil {
		t.Fatal(s, ok, err)
	}
	if _, ok, err := e.ContainerState(ctx, "y"); ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestRemoveTagNeverForces(t *testing.T) {
	f := execx.NewFake(t, step("", "docker", "image", "rm", "app:qs-abc"))
	if err := NewCLI(f).RemoveTag(ctx, "app:qs-abc"); err != nil {
		t.Fatal(err)
	}
	f.AssertDone()
}
