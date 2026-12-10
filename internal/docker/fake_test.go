package docker

import "testing"

func TestFakeSatisfiesEngine(t *testing.T) {
	f := &Fake{Images: []Image{{ID: "sha256:1", RepoTags: []string{"a:latest"}}}, Containers: map[string]string{"c": "running"}}
	if err := f.Tag(ctx, "a:latest", "a:qs-1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.ImageExists(ctx, "a:qs-1"); !ok {
		t.Fatal("tag missing")
	}
	if f.RemoveContainer(ctx, "c") == nil {
		t.Fatal("running container must not be removed")
	}
	if err := f.RemoveImage(ctx, "sha256:1"); err != nil || len(f.Images) != 0 {
		t.Fatal(err)
	}
}
