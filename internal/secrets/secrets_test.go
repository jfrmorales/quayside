package secrets

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/jfrmorales/quayside/internal/config"
)

func inode(t *testing.T, p string) uint64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

func setup(t *testing.T, content string) (Item, FakeDecryptor, string) {
	t.Helper()
	dir := t.TempDir()
	it := Item{Source: "/repo/app.env.sops", Dest: filepath.Join(dir, "app.env"), Mode: 0o600}
	return it, FakeDecryptor{it.Source: []byte(content)}, dir
}

func TestApplyWritesMissing(t *testing.T) {
	it, dec, dir := setup(t, "TOKEN=abcd1234\n")
	rep, err := Apply(context.Background(), []Item{it}, dec)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Changed() || rep.Items[0].Reasons[0] != ReasonMissing {
		t.Fatalf("report: %+v", rep)
	}
	b, _ := os.ReadFile(it.Dest)
	if string(b) != "TOKEN=abcd1234\n" {
		t.Fatalf("content %q", b)
	}
	fi, _ := os.Stat(it.Dest)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("temp file left behind: %v", ents)
	}
	if !reflect.DeepEqual(rep.Values, []string{"abcd1234"}) {
		t.Fatalf("values %v", rep.Values)
	}
}

func TestApplyUnchangedDoesNotWrite(t *testing.T) {
	it, dec, _ := setup(t, "TOKEN=abcd1234\n")
	if _, err := Apply(context.Background(), []Item{it}, dec); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(it.Dest)
	ino := inode(t, it.Dest)
	rep, err := Apply(context.Background(), []Item{it}, dec)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Changed() {
		t.Fatalf("expected unchanged: %+v", rep)
	}
	after, _ := os.Stat(it.Dest)
	if !after.ModTime().Equal(before.ModTime()) || inode(t, it.Dest) != ino {
		t.Fatal("file was rewritten")
	}
	if len(rep.Values) != 1 {
		t.Fatalf("values still expected when unchanged: %v", rep.Values)
	}
}

func TestApplyContentChangeReplacesAtomically(t *testing.T) {
	it, dec, _ := setup(t, "A=newvalue1\n")
	os.WriteFile(it.Dest, []byte("A=old\n"), 0o600)
	ino := inode(t, it.Dest)
	rep, err := Apply(context.Background(), []Item{it}, dec)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Changed() || rep.Items[0].Reasons[0] != ReasonContent {
		t.Fatalf("%+v", rep)
	}
	if inode(t, it.Dest) == ino {
		t.Fatal("expected rename of a new inode (atomic replace)")
	}
	b, _ := os.ReadFile(it.Dest)
	if string(b) != "A=newvalue1\n" {
		t.Fatalf("%q", b)
	}
}

func TestApplyFixesModeOnly(t *testing.T) {
	it, dec, _ := setup(t, "A=somevalue\n")
	it.Mode = 0o640
	os.WriteFile(it.Dest, []byte("A=somevalue\n"), 0o644)
	os.Chmod(it.Dest, 0o644)
	ino := inode(t, it.Dest)
	rep, err := Apply(context.Background(), []Item{it}, dec)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Changed() || !reflect.DeepEqual(rep.Items[0].Reasons, []Reason{ReasonMode}) {
		t.Fatalf("%+v", rep)
	}
	fi, _ := os.Stat(it.Dest)
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if inode(t, it.Dest) != ino {
		t.Fatal("content was rewritten for a mode-only fix")
	}
}

func TestApplyOwnerCurrentUser(t *testing.T) {
	it, dec, _ := setup(t, "A=somevalue\n")
	it.Owner = strconv.Itoa(os.Getuid())
	if _, err := Apply(context.Background(), []Item{it}, dec); err != nil {
		t.Fatal(err)
	}
	rep, err := Check(context.Background(), []Item{it}, dec)
	if err != nil || rep.Changed() {
		t.Fatalf("%v %+v", err, rep)
	}
}

func TestApplyMissingDestDirErrors(t *testing.T) {
	it, dec, dir := setup(t, "A=somevalue\n")
	it.Dest = filepath.Join(dir, "nope", "app.env")
	rep, err := Apply(context.Background(), []Item{it}, dec)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "somevalue") {
		t.Fatalf("plaintext leaked in error: %v", err)
	}
	if len(rep.Values) != 1 {
		t.Fatalf("values should survive an error: %v", rep.Values)
	}
}

func TestApplyDecryptError(t *testing.T) {
	it, _, _ := setup(t, "")
	_, err := Apply(context.Background(), []Item{it}, FakeDecryptor{})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestApplyRejectsRelativeDest(t *testing.T) {
	it, dec, _ := setup(t, "A=b\n")
	it.Dest = "rel/app.env"
	if _, err := Apply(context.Background(), []Item{it}, dec); err == nil {
		t.Fatal("expected error")
	}
}

func TestCheckWritesNothing(t *testing.T) {
	it, dec, dir := setup(t, "A=somevalue\n")
	rep, err := Check(context.Background(), []Item{it}, dec)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Changed() || rep.Items[0].Reasons[0] != ReasonMissing {
		t.Fatalf("%+v", rep)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("check wrote: %v", ents)
	}

	os.WriteFile(it.Dest, []byte("A=other\n"), 0o644)
	os.Chmod(it.Dest, 0o644)
	rep, _ = Check(context.Background(), []Item{it}, dec)
	want := []Reason{ReasonContent, ReasonMode}
	if !reflect.DeepEqual(rep.Items[0].Reasons, want) {
		t.Fatalf("got %v want %v", rep.Items[0].Reasons, want)
	}
	b, _ := os.ReadFile(it.Dest)
	if string(b) != "A=other\n" {
		t.Fatal("check modified the file")
	}
	fi, _ := os.Stat(it.Dest)
	if fi.Mode().Perm() != 0o644 {
		t.Fatal("check changed the mode")
	}
}

func TestApplyReplacesSymlink(t *testing.T) {
	it, dec, dir := setup(t, "A=somevalue\n")
	target := filepath.Join(dir, "target")
	os.WriteFile(target, []byte("A=somevalue\n"), 0o600)
	os.Symlink(target, it.Dest)
	rep, err := Apply(context.Background(), []Item{it}, dec)
	if err != nil || !rep.Changed() || rep.Items[0].Reasons[0] != ReasonType {
		t.Fatalf("%v %+v", err, rep)
	}
	fi, _ := os.Lstat(it.Dest)
	if !fi.Mode().IsRegular() {
		t.Fatal("symlink not replaced")
	}
}

func TestResolve(t *testing.T) {
	proj := config.Project{
		Path: "/srv/shop",
		Secrets: []config.Secret{
			{Source: "repo", File: "secrets/app.env.sops", Dest: "app.env", Mode: "0640", Owner: "root"},
			{Source: "central", File: "shop/db.yaml", Dest: "conf/db.yaml"},
		},
	}
	opts := ResolveOptions{
		ComposeDir: "/srv/shop/deploy",
		Sources:    map[string]config.SecretSource{"central": {Path: "/srv/central"}},
	}
	items, err := Resolve(proj, opts)
	if err != nil {
		t.Fatal(err)
	}
	want := []Item{
		{Source: "/srv/shop/secrets/app.env.sops", Dest: "/srv/shop/deploy/app.env", Mode: 0o640, Owner: "root"},
		{Source: "/srv/central/shop/db.yaml", Dest: "/srv/shop/deploy/conf/db.yaml", Mode: 0o600},
	}
	if !reflect.DeepEqual(items, want) {
		t.Fatalf("got %+v", items)
	}
}

func TestResolveRefusesEscapes(t *testing.T) {
	opts := ResolveOptions{ComposeDir: "/srv/shop", Sources: map[string]config.SecretSource{"c": {Path: "/srv/c"}}}
	cases := map[string]config.Secret{
		"dest dotdot":   {Source: "repo", File: "a.sops", Dest: "../x"},
		"dest absolute": {Source: "repo", File: "a.sops", Dest: "/etc/passwd"},
		"dest dot":      {Source: "repo", File: "a.sops", Dest: "."},
		"file dotdot":   {Source: "c", File: "../../etc/shadow", Dest: "x"},
		"file absolute": {Source: "repo", File: "/etc/shadow", Dest: "x"},
		"file empty":    {Source: "repo", File: "", Dest: "x"},
		"unknown src":   {Source: "nope", File: "a", Dest: "x"},
		"bad mode":      {Source: "repo", File: "a", Dest: "x", Mode: "9999"},
	}
	for name, s := range cases {
		if _, err := Resolve(config.Project{Path: "/srv/shop", Secrets: []config.Secret{s}}, opts); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestFormatForPath(t *testing.T) {
	for p, want := range map[string]Format{
		"app.env": FormatDotenv, "app.env.sops": FormatDotenv, ".env": FormatDotenv,
		"a.json": FormatJSON, "a.json.sops": FormatJSON,
		"a.yaml": FormatYAML, "a.yml.sops": FormatYAML, "A.YML": FormatYAML,
		"key.pem": FormatBinary, "cert.sops": FormatBinary, "noext": FormatBinary,
	} {
		if got := FormatForPath(p); got != want {
			t.Errorf("%s: got %s want %s", p, got, want)
		}
	}
}

func TestValuesDotenv(t *testing.T) {
	in := `# comment
export A="quoted value"
B='single quoted'
C=plain-value # trailing comment
D=abc
E=
EMPTYLINE
F="esc\"aped\nline"
`
	got := Values(FormatDotenv, []byte(in))
	for _, w := range []string{"quoted value", "single quoted", "plain-value", "esc\"aped\nline", "esc\"aped"} {
		if !contains(got, w) {
			t.Errorf("missing %q in %q", w, got)
		}
	}
	for _, bad := range []string{"abc", "plain-value # trailing comment", "comment"} {
		if contains(got, bad) {
			t.Errorf("unexpected %q", bad)
		}
	}
	for i := 1; i < len(got); i++ {
		if len(got[i-1]) < len(got[i]) {
			t.Fatalf("not sorted longest first: %q", got)
		}
	}
}

func TestValuesJSONYAMLBinary(t *testing.T) {
	j := Values(FormatJSON, []byte(`{"a":"secret-one","n":12345,"o":{"b":["secret-two","x"]}}`))
	if !reflect.DeepEqual(sorted(j), []string{"secret-one", "secret-two"}) {
		t.Fatalf("json %q", j)
	}
	y := Values(FormatYAML, []byte("a: yaml-secret\nl:\n  - list-secret\nk: 99999\n---\nb: second-doc\n"))
	if !reflect.DeepEqual(sorted(y), []string{"list-secret", "second-doc", "yaml-secret"}) {
		t.Fatalf("yaml %q", y)
	}
	if b := Values(FormatBinary, []byte("  raw-token-value\n")); !reflect.DeepEqual(b, []string{"raw-token-value"}) {
		t.Fatalf("binary %q", b)
	}
	if b := Values(FormatBinary, []byte{0, 1, 2, 3, 4, 5}); len(b) != 0 {
		t.Fatalf("binary non-text %q", b)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func sorted(l []string) []string {
	c := append([]string(nil), l...)
	for i := range c {
		for j := i + 1; j < len(c); j++ {
			if c[j] < c[i] {
				c[i], c[j] = c[j], c[i]
			}
		}
	}
	return c
}
