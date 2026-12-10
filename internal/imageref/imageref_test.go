package imageref

import "testing"

const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestRepository(t *testing.T) {
	tests := []struct {
		ref     string
		want    string
		wantErr bool
	}{
		{"foo", "foo", false},
		{"foo:latest", "foo", false},
		{"foo:1.2.3", "foo", false},
		{"foo@" + digest, "foo", false},
		{"foo:1.2@" + digest, "foo", false},
		{"registry:5000/foo", "registry:5000/foo", false},
		{"registry:5000/foo:1", "registry:5000/foo", false},
		{"registry:5000/foo@" + digest, "registry:5000/foo", false},
		{"localhost:5000/a/b:tag", "localhost:5000/a/b", false},
		{"registry.example/team/app:v2", "registry.example/team/app", false},
		{"docker.io/library/nginx:1.27", "docker.io/library/nginx", false},
		{"nginx", "nginx", false},
		{"shop-web", "shop-web", false},
		{"ghcr.io/org/app", "ghcr.io/org/app", false},
		{"", "", true},
		{"Foo", "", true},
		{"foo:", "", true},
		{"foo bar", "", true},
		{"@" + digest, "", true},
		{"foo@sha256:short", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.ref, func(t *testing.T) {
			got, err := Repository(tc.ref)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsDigestPinned(t *testing.T) {
	tests := []struct {
		ref  string
		want bool
	}{
		{"foo", false},
		{"foo:latest", false},
		{"foo@" + digest, true},
		{"foo:1.2@" + digest, true},
		{"registry:5000/foo", false},
		{"registry:5000/foo@" + digest, true},
		{"", false},
		{"not a ref", false},
		{"foo@sha256:short", false},
	}
	for _, tc := range tests {
		if got := IsDigestPinned(tc.ref); got != tc.want {
			t.Errorf("IsDigestPinned(%q) = %v, want %v", tc.ref, got, tc.want)
		}
	}
}

func TestComposeImage(t *testing.T) {
	tests := []struct {
		project, service, image string
		wantRef, wantRepo       string
	}{
		{"shop", "web", "", "shop-web", "shop-web"},
		{"shop", "web", "registry:5000/shop/web:1", "registry:5000/shop/web:1", "registry:5000/shop/web"},
		{"shop", "web", "nginx:1.27", "nginx:1.27", "nginx"},
		{"shop", "db", "postgres@" + digest, "postgres@" + digest, "postgres"},
		{"my.shop", "api_v2", "", "my.shop-api_v2", "my.shop-api_v2"},
	}
	for _, tc := range tests {
		if got := ComposeImage(tc.project, tc.service, tc.image); got != tc.wantRef {
			t.Errorf("ComposeImage = %q, want %q", got, tc.wantRef)
		}
		got, err := ComposeImageRepository(tc.project, tc.service, tc.image)
		if err != nil || got != tc.wantRepo {
			t.Errorf("ComposeImageRepository = %q, %v, want %q", got, err, tc.wantRepo)
		}
	}
}

func TestComposeImageRepositoryInvalid(t *testing.T) {
	if _, err := ComposeImageRepository("Shop", "web", ""); err == nil {
		t.Error("uppercase default name should be reported as invalid")
	}
}
