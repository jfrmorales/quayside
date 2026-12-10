package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var testEnv = Env{Home: "/home/alice", Username: "alice", UID: 1000}
var rootEnv = Env{Home: "/root", Username: "root", UID: 0}

const validHost = `
state_dir: ~/.local/state/quayside
build_concurrency: 2
age_key_file: ~/.config/sops/age/keys.txt
poll_interval: 10m
listen:
  addr: 127.0.0.1:9180
secret_sources:
  central:
    repo: git@forge.example:me/secrets.git
    path: ~/infra/secrets
projects:
  shop:
    repo: git@forge.example:me/shop.git
    path: ~/repositories/shop
    branch: release
    webhook_secret_file: ~/.config/quayside/hooks/shop.secret
    secrets:
      - source: central
        file: shop/app.env.sops
        dest: .env
        mode: "0600"
      - source: repo
        file: secrets/x.sops
        dest: conf/x.env
        mode: "0640"
        owner: alice
`

func locations(ps Problems) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Location)
	}
	return out
}

func TestParseHostValid(t *testing.T) {
	h, ps := ParseHost([]byte(validHost), testEnv)
	if len(ps) != 0 {
		t.Fatalf("unexpected problems: %v", ps)
	}
	if h.StateDir != "/home/alice/.local/state/quayside" {
		t.Errorf("state_dir = %q", h.StateDir)
	}
	if h.BuildConcurrency != 2 || h.PollInterval.D() != 10*time.Minute {
		t.Errorf("got %d %s", h.BuildConcurrency, h.PollInterval)
	}
	p := h.Projects["shop"]
	if p.Path != "/home/alice/repositories/shop" || p.WebhookSecretFile != "/home/alice/.config/quayside/hooks/shop.secret" {
		t.Errorf("project paths not expanded: %+v", p)
	}
	if h.SecretSources["central"].Path != "/home/alice/infra/secrets" {
		t.Errorf("secret source path = %q", h.SecretSources["central"].Path)
	}
	if h.AgeKeyFile != "/home/alice/.config/sops/age/keys.txt" {
		t.Errorf("age_key_file = %q", h.AgeKeyFile)
	}
}

func TestHostDefaults(t *testing.T) {
	for name, doc := range map[string]string{"empty": "", "comment": "# nothing\n", "projects only": "projects: {}\n"} {
		t.Run(name, func(t *testing.T) {
			h, ps := ParseHost([]byte(doc), testEnv)
			if len(ps) != 0 {
				t.Fatalf("problems: %v", ps)
			}
			if h.StateDir != "/home/alice/.local/state/quayside" {
				t.Errorf("state_dir = %q", h.StateDir)
			}
			if h.BuildConcurrency != 1 {
				t.Errorf("build_concurrency = %d", h.BuildConcurrency)
			}
			if h.BuildxKeepStorage != "10GB" {
				t.Errorf("buildx_keep_storage = %q", h.BuildxKeepStorage)
			}
			if h.PollInterval.D() != 5*time.Minute {
				t.Errorf("poll_interval = %s", h.PollInterval)
			}
		})
	}
}

func TestSecretModeDefault(t *testing.T) {
	doc := `
projects:
  shop:
    repo: r
    path: /srv/shop
    secrets:
      - {source: repo, file: a.sops, dest: .env}
`
	h, ps := ParseHost([]byte(doc), testEnv)
	if len(ps) != 0 {
		t.Fatal(ps)
	}
	if m := h.Projects["shop"].Secrets[0].Mode; m != "0600" {
		t.Errorf("mode = %q", m)
	}
}

func TestExpandHome(t *testing.T) {
	for in, want := range map[string]string{
		"~":          "/home/alice",
		"~/x/y":      "/home/alice/x/y",
		"/abs/x":     "/abs/x",
		"rel/x":      "rel/x",
		"~bob/x":     "~bob/x",
		"":           "",
		"/a/~/b":     "/a/~/b",
		"~/":         "/home/alice",
		"~/a/../b/c": "/home/alice/b/c",
	} {
		if got := expandHome(in, "/home/alice"); got != want {
			t.Errorf("expandHome(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHostProblems(t *testing.T) {
	proj := func(extra string) string {
		return "secret_sources:\n  central: {repo: r, path: /srv/s}\nprojects:\n  shop:\n    repo: r\n    path: /srv/shop\n" + extra
	}
	secret := func(fields string) string {
		return proj("    secrets:\n      - " + fields + "\n")
	}
	tests := []struct {
		name string
		doc  string
		env  Env
		want []string // locations, in order
		msg  string   // substring expected in some message
	}{
		{"bad project name uppercase", "projects:\n  Shop: {repo: r, path: /a}\n", testEnv, []string{"projects.Shop"}, "invalid project name"},
		{"bad project name leading dash", "projects:\n  -x: {repo: r, path: /a}\n", testEnv, []string{"projects.-x"}, "invalid project name"},
		{"bad project name slash", "projects:\n  \"a/b\": {repo: r, path: /a}\n", testEnv, []string{"projects.a/b"}, "invalid project name"},
		{"missing repo", "projects:\n  shop: {path: /a}\n", testEnv, []string{"projects.shop.repo"}, "required"},
		{"missing path", "projects:\n  shop: {repo: r}\n", testEnv, []string{"projects.shop.path"}, "required"},
		{"relative path", "projects:\n  shop: {repo: r, path: rel/x}\n", testEnv, []string{"projects.shop.path"}, "absolute"},
		{"tilde user path", "projects:\n  shop: {repo: r, path: \"~bob/x\"}\n", testEnv, []string{"projects.shop.path"}, "absolute"},
		{"relative webhook secret", proj("    webhook_secret_file: rel\n"), testEnv, []string{"projects.shop.webhook_secret_file"}, "absolute"},
		{"relative state dir", "state_dir: rel\n", testEnv, []string{"state_dir"}, "absolute"},
		{"relative age key", "age_key_file: keys.txt\n", testEnv, []string{"age_key_file"}, "absolute"},
		{"branch with dash", proj("    branch: -x\n"), testEnv, []string{"projects.shop.branch"}, "invalid branch"},
		{"branch with space", proj("    branch: \"a b\"\n"), testEnv, []string{"projects.shop.branch"}, "invalid branch"},
		{"build concurrency zero", "build_concurrency: 0\n", testEnv, []string{"build_concurrency"}, ">= 1"},
		{"build concurrency negative", "build_concurrency: -1\n", testEnv, []string{"build_concurrency"}, ">= 1"},
		{"keep storage default ok", "buildx_keep_storage: 500mb\n", testEnv, nil, ""},
		{"keep storage garbage", "buildx_keep_storage: lots\n", testEnv, []string{"buildx_keep_storage"}, "size"},
		{"keep storage empty", "buildx_keep_storage: \"\"\n", testEnv, []string{"buildx_keep_storage"}, "size"},
		{"poll interval zero", "poll_interval: 0s\n", testEnv, []string{"poll_interval"}, "positive"},
		{"poll interval negative", "poll_interval: -5m\n", testEnv, []string{"poll_interval"}, "positive"},
		{"poll interval garbage", "poll_interval: soon\n", testEnv, []string{"line 1"}, "invalid duration"},
		{"listen no port", "listen: {addr: localhost}\n", testEnv, []string{"listen.addr"}, "host:port"},
		{"secret source missing repo", "secret_sources:\n  c: {path: /a}\n", testEnv, []string{"secret_sources.c.repo"}, "required"},
		{"secret source relative path", "secret_sources:\n  c: {repo: r, path: a}\n", testEnv, []string{"secret_sources.c.path"}, "absolute"},
		{"secret source named repo", "secret_sources:\n  repo: {repo: r, path: /a}\n", testEnv, []string{"secret_sources.repo"}, "reserved"},
		{"unknown source", secret("{source: nope, file: a, dest: .env, mode: \"0600\"}"), testEnv, []string{"projects.shop.secrets[0].source"}, "unknown secret source"},
		{"missing source", secret("{file: a, dest: .env, mode: \"0600\"}"), testEnv, []string{"projects.shop.secrets[0].source"}, "required"},
		{"missing file", secret("{source: repo, dest: .env}"), testEnv, []string{"projects.shop.secrets[0].file"}, "required"},
		{"file escapes", secret("{source: repo, file: ../a, dest: .env}"), testEnv, []string{"projects.shop.secrets[0].file"}, "relative"},
		{"file absolute", secret("{source: repo, file: /a, dest: .env}"), testEnv, []string{"projects.shop.secrets[0].file"}, "relative"},
		{"missing dest", secret("{source: repo, file: a}"), testEnv, []string{"projects.shop.secrets[0].dest"}, "required"},
		{"dest absolute", secret("{source: repo, file: a, dest: /etc/x}"), testEnv, []string{"projects.shop.secrets[0].dest"}, "absolute"},
		{"dest escapes", secret("{source: repo, file: a, dest: ../x}"), testEnv, []string{"projects.shop.secrets[0].dest"}, "escape"},
		{"dest escapes via subdir", secret("{source: repo, file: a, dest: a/../../x}"), testEnv, []string{"projects.shop.secrets[0].dest"}, "escape"},
		{"dest is dot", secret("{source: repo, file: a, dest: .}"), testEnv, []string{"projects.shop.secrets[0].dest"}, "name a file"},
		{"mode decimal word", secret("{source: repo, file: a, dest: x, mode: rw}"), testEnv, []string{"projects.shop.secrets[0].mode"}, "octal"},
		{"mode eight", secret("{source: repo, file: a, dest: x, mode: \"0680\"}"), testEnv, []string{"projects.shop.secrets[0].mode"}, "octal"},
		{"mode too long", secret("{source: repo, file: a, dest: x, mode: \"06000\"}"), testEnv, []string{"projects.shop.secrets[0].mode"}, "octal"},
		{"owner other user", secret("{source: repo, file: a, dest: x, owner: bob}"), testEnv, []string{"projects.shop.secrets[0].owner"}, "cannot be applied"},
		{"owner with group non-root", secret("{source: repo, file: a, dest: x, owner: \"alice:docker\"}"), testEnv, []string{"projects.shop.secrets[0].owner"}, "cannot be applied"},
		{"owner malformed", secret("{source: repo, file: a, dest: x, owner: \"alice:\"}"), testEnv, []string{"projects.shop.secrets[0].owner"}, "user:group"},
		{"unknown field", "bogus: 1\n", testEnv, []string{"line 1"}, `unknown field "bogus"`},
		{"unknown nested field", "projects:\n  shop:\n    repo: r\n    path: /a\n    colour: red\n", testEnv, []string{"line 5"}, `unknown field "colour"`},
		{"wrong type", "build_concurrency: many\n", testEnv, []string{"line 1"}, "cannot unmarshal"},
		{"syntax error", "projects: [\n", testEnv, []string{""}, "did not find"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, ps := ParseHost([]byte(tc.doc), tc.env)
			if got := locations(ps); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("locations = %q, want %q (problems: %v)", got, tc.want, ps)
			}
			if !strings.Contains(ps.Error(), tc.msg) {
				t.Errorf("problems %q do not contain %q", ps.Error(), tc.msg)
			}
		})
	}
}

func TestOwnerAllowed(t *testing.T) {
	doc := func(owner string) string {
		return "projects:\n  shop:\n    repo: r\n    path: /a\n    secrets:\n      - {source: repo, file: a, dest: x, owner: \"" + owner + "\"}\n"
	}
	cases := []struct {
		env   Env
		owner string
		ok    bool
	}{
		{testEnv, "alice", true},
		{testEnv, "bob", false},
		{rootEnv, "bob", true},
		{rootEnv, "bob:docker", true},
		{rootEnv, "root", true},
	}
	for _, c := range cases {
		_, ps := ParseHost([]byte(doc(c.owner)), c.env)
		if (len(ps) == 0) != c.ok {
			t.Errorf("env %s owner %q: ok=%v problems=%v", c.env.Username, c.owner, c.ok, ps)
		}
	}
}

func TestAllProblemsReported(t *testing.T) {
	doc := `
build_concurrency: 0
poll_interval: -1s
projects:
  Bad:
    path: rel
    secrets:
      - source: nope
        dest: /abs
        mode: xyz
`
	_, ps := ParseHost([]byte(doc), testEnv)
	want := []string{
		"build_concurrency", "poll_interval",
		"projects.Bad", "projects.Bad.repo", "projects.Bad.path",
		"projects.Bad.secrets[0].source", "projects.Bad.secrets[0].file",
		"projects.Bad.secrets[0].dest", "projects.Bad.secrets[0].mode",
	}
	if got := locations(ps); !reflect.DeepEqual(got, want) {
		t.Fatalf("locations:\n got %q\nwant %q", got, want)
	}
}

func TestProblemString(t *testing.T) {
	if s := (Problem{Location: "a.b", Message: "bad"}).String(); s != "a.b: bad" {
		t.Error(s)
	}
	if s := (Problem{Message: "bad"}).String(); s != "bad" {
		t.Error(s)
	}
}

func TestHostConfigPath(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := HostConfigPath("/x/c.yaml", testEnv, env(map[string]string{"QUAYSIDE_CONFIG": "/y"})); got != "/x/c.yaml" {
		t.Errorf("flag should win: %q", got)
	}
	if got := HostConfigPath("", testEnv, env(map[string]string{"QUAYSIDE_CONFIG": "~/y.yaml"})); got != "/home/alice/y.yaml" {
		t.Errorf("env: %q", got)
	}
	if got := HostConfigPath("", testEnv, env(nil)); got != "/home/alice/.config/quayside/config.yaml" {
		t.Errorf("default: %q", got)
	}
}

func writeFiles(t *testing.T, dir string, files ...string) {
	t.Helper()
	for _, f := range files {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("services: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectDefaults(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "docker-compose.yml")
	p, exists, ps, err := LoadProjectFile(dir)
	if err != nil || exists || len(ps) != 0 {
		t.Fatalf("err=%v exists=%v ps=%v", err, exists, ps)
	}
	want := ProjectFile{
		Compose:  Compose{Dir: ".", Files: []string{"docker-compose.yml"}},
		Health:   Health{Timeout: Duration(3 * time.Minute), StableAfter: Duration(20 * time.Second), MaxRestarts: 2},
		Rollback: Rollback{Keep: 3},
		Hooks:    Hooks{Timeout: Duration(10 * time.Minute)},
	}
	if !reflect.DeepEqual(*p, want) {
		t.Errorf("got %+v\nwant %+v", *p, want)
	}
}

func TestComposeFileDefault(t *testing.T) {
	// A single compose file is picked whatever its name.
	for _, name := range []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml", "docker-compose.prod.yml"} {
		dir := t.TempDir()
		writeFiles(t, dir, name, "README.md", "config.yml")
		p, _, ps, _ := LoadProjectFile(dir)
		if len(ps) != 0 || !reflect.DeepEqual(p.Compose.Files, []string{name}) {
			t.Errorf("%s: files=%v ps=%v", name, p.Compose.Files, ps)
		}
	}
}

func TestComposeFileDefaultAmbiguous(t *testing.T) {
	// Several compose files: picking one would be a guess (the classic trap is
	// a development docker-compose.yml next to docker-compose.prod.yml).
	cases := [][]string{
		{"docker-compose.yml", "docker-compose.prod.yml"},
		{"docker-compose.yml", "docker-compose.override.yml"},
		{"compose.yaml", "compose.yml"},
	}
	for _, files := range cases {
		dir := t.TempDir()
		writeFiles(t, dir, files...)
		p, _, ps, _ := LoadProjectFile(dir)
		if len(p.Compose.Files) != 0 || len(ps) != 1 || ps[0].Location != "compose.files" ||
			!strings.Contains(ps[0].Message, "several compose files") {
			t.Errorf("%v: files=%v ps=%v", files, p.Compose.Files, ps)
		}
	}
	// Setting compose.files explicitly resolves it.
	dir := t.TempDir()
	writeFiles(t, dir, "docker-compose.yml", "docker-compose.prod.yml")
	p, ps := ParseProjectFile([]byte("compose:\n  files: [docker-compose.prod.yml]\n"), dir)
	if len(ps) != 0 || !reflect.DeepEqual(p.Compose.Files, []string{"docker-compose.prod.yml"}) {
		t.Errorf("explicit: files=%v ps=%v", p.Compose.Files, ps)
	}
}

func TestComposeFileDefaultInSubdir(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "deploy/compose.yml")
	p, ps := ParseProjectFile([]byte("compose:\n  dir: deploy\n"), dir)
	if len(ps) != 0 || !reflect.DeepEqual(p.Compose.Files, []string{"compose.yml"}) {
		t.Errorf("files=%v ps=%v", p.Compose.Files, ps)
	}
}

func TestNoComposeFileFound(t *testing.T) {
	_, ps := ParseProjectFile(nil, t.TempDir())
	if got := locations(ps); !reflect.DeepEqual(got, []string{"compose.files"}) {
		t.Errorf("got %v", ps)
	}
}

func TestProjectFileValid(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "scripts/ci-hooks.sh")
	doc := `
compose:
  dir: deploy
  files: [compose.yaml, compose.prod.yaml]
health: {timeout: 5m, stable_after: 30s, max_restarts: 4}
rollback: {keep: 5}
hooks: {timeout: 1m, legacy_bash: scripts/ci-hooks.sh}
`
	p, ps := ParseProjectFile([]byte(doc), dir)
	if len(ps) != 0 {
		t.Fatal(ps)
	}
	if p.Health.Timeout.D() != 5*time.Minute || p.Health.MaxRestarts != 4 || p.Rollback.Keep != 5 || p.Hooks.LegacyBash != "scripts/ci-hooks.sh" {
		t.Errorf("%+v", p)
	}
}

func TestProjectFileProblems(t *testing.T) {
	base := "compose: {files: [c.yaml]}\n"
	tests := []struct {
		name string
		doc  string
		want []string
		msg  string
	}{
		{"dir absolute", "compose: {dir: /etc, files: [c.yaml]}\n", []string{"compose.dir"}, "absolute"},
		{"dir escapes", "compose: {dir: ../x, files: [c.yaml]}\n", []string{"compose.dir"}, "inside the repo"},
		{"dir escapes sneaky", "compose: {dir: a/../../x, files: [c.yaml]}\n", []string{"compose.dir"}, "inside the repo"},
		{"file absolute", "compose: {files: [/etc/c.yaml]}\n", []string{"compose.files[0]"}, "absolute"},
		{"file escapes", "compose: {dir: d, files: [../../c.yaml]}\n", []string{"compose.files[0]"}, "inside the repo"},
		{"file empty", "compose: {files: [\"\"]}\n", []string{"compose.files[0]"}, "empty"},
		{"timeout zero", base + "health: {timeout: 0s}\n", []string{"health.timeout"}, "positive"},
		{"stable negative", base + "health: {stable_after: -1s}\n", []string{"health.stable_after"}, "positive"},
		{"max restarts zero", base + "health: {max_restarts: 0}\n", []string{"health.max_restarts"}, ">= 1"},
		{"keep zero", base + "rollback: {keep: 0}\n", []string{"rollback.keep"}, ">= 1"},
		{"hooks timeout zero", base + "hooks: {timeout: 0s}\n", []string{"hooks.timeout"}, "positive"},
		{"legacy absolute", base + "hooks: {legacy_bash: /etc/hooks.sh}\n", []string{"hooks.legacy_bash"}, "absolute"},
		{"legacy escapes", base + "hooks: {legacy_bash: ../hooks.sh}\n", []string{"hooks.legacy_bash"}, "inside the repo"},
		{"bad duration", base + "health: {timeout: 3 minutes}\n", []string{"line 2"}, "invalid duration"},
		{"unknown field", base + "extra: 1\n", []string{"line 2"}, `unknown field "extra"`},
		{"unknown nested field", base + "health: {timeouts: 1m}\n", []string{"line 2"}, `unknown field "timeouts"`},
		{"several", base + "health: {timeout: 0s, max_restarts: 0}\nrollback: {keep: 0}\n", []string{"health.timeout", "health.max_restarts", "rollback.keep"}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, ps := ParseProjectFile([]byte(tc.doc), t.TempDir())
			if got := locations(ps); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("locations = %q, want %q (%v)", got, tc.want, ps)
			}
			if !strings.Contains(ps.Error(), tc.msg) {
				t.Errorf("%q does not contain %q", ps.Error(), tc.msg)
			}
		})
	}
}

func TestLegacyBashMustExist(t *testing.T) {
	doc := "compose: {files: [c.yaml]}\nhooks: {legacy_bash: scripts/h.sh}\n"
	dir := t.TempDir()
	_, ps := ParseProjectFile([]byte(doc), dir)
	if got := locations(ps); !reflect.DeepEqual(got, []string{"hooks.legacy_bash"}) || !strings.Contains(ps.Error(), "not found") {
		t.Fatalf("missing file: %v", ps)
	}
	if err := os.MkdirAll(filepath.Join(dir, "scripts", "h.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ps = ParseProjectFile([]byte(doc), dir); !strings.Contains(ps.Error(), "not a regular file") {
		t.Fatalf("directory: %v", ps)
	}
	dir = t.TempDir()
	writeFiles(t, dir, "scripts/h.sh")
	if _, ps = ParseProjectFile([]byte(doc), dir); len(ps) != 0 {
		t.Fatalf("existing file: %v", ps)
	}
}

func TestLoadHostMissingFile(t *testing.T) {
	_, _, err := LoadHost(filepath.Join(t.TempDir(), "nope.yaml"), testEnv)
	if !os.IsNotExist(err) && err == nil {
		t.Fatal("expected error")
	}
}

func TestExamples(t *testing.T) {
	env := testEnv
	h, ps, err := LoadHost("../../examples/config.yaml", env)
	if err != nil || len(ps) != 0 {
		t.Fatalf("host example: err=%v problems=%v", err, ps)
	}
	if _, ok := h.Projects["shop"]; !ok {
		t.Error("example host config has no project shop")
	}

	data, err := os.ReadFile("../../examples/.quayside.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFiles(t, dir, "deploy/compose.yaml", "deploy/compose.prod.yaml", "scripts/ci-hooks.sh")
	if _, ps := ParseProjectFile(data, dir); len(ps) != 0 {
		t.Fatalf("project example: %v", ps)
	}
}
