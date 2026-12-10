package secrets

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"
	"github.com/getsops/sops/v3"
	"github.com/getsops/sops/v3/aes"
	sopsage "github.com/getsops/sops/v3/age"
	"github.com/getsops/sops/v3/cmd/sops/common"
	"github.com/getsops/sops/v3/cmd/sops/formats"
	"github.com/getsops/sops/v3/config"
	"github.com/getsops/sops/v3/version"
)

// encryptWithSops encrypts plaintext for the age recipient using the sops
// library, the same way `sops encrypt` does.
func encryptWithSops(t *testing.T, format formats.Format, plaintext []byte, recipient string) []byte {
	t.Helper()
	store := common.StoreForFormat(format, config.NewStoresConfig())
	branches, err := store.LoadPlainFile(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	mk, err := sopsage.MasterKeyFromRecipient(recipient)
	if err != nil {
		t.Fatal(err)
	}
	tree := sops.Tree{
		Branches: branches,
		Metadata: sops.Metadata{
			KeyGroups: []sops.KeyGroup{{mk}},
			Version:   version.Version,
		},
	}
	dataKey, errs := tree.GenerateDataKey()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if err := common.EncryptTree(common.EncryptTreeOpts{DataKey: dataKey, Tree: &tree, Cipher: aes.NewCipher()}); err != nil {
		t.Fatal(err)
	}
	out, err := store.EmitEncryptedFile(tree)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSopsDecryptorRealAge(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "keys.txt")
	if err := os.WriteFile(keyFile, []byte(id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		format formats.Format
		plain  string
	}{
		"app.env.sops":   {formats.Dotenv, "API_TOKEN=real-sops-secret\nOTHER=value\n"},
		"conf.json":      {formats.Json, `{"password": "json-secret-value"}`},
		"conf.yaml.sops": {formats.Yaml, "password: yaml-secret-value\n"},
	}
	t.Setenv("SOPS_AGE_KEY_FILE", "") // restored by the test framework
	dec, err := NewSopsDecryptor(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range cases {
		enc := encryptWithSops(t, c.format, []byte(c.plain), id.Recipient().String())
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, enc, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := dec.Decrypt(context.Background(), path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(got) != c.plain && c.format == formats.Dotenv {
			t.Fatalf("%s: got %q want %q", name, got, c.plain)
		}
		if len(Values(FormatForPath(path), got)) == 0 {
			t.Fatalf("%s: no values extracted from %q", name, got)
		}
	}

	// End to end through Apply.
	dest := filepath.Join(dir, "out.env")
	src := filepath.Join(dir, "app.env.sops")
	rep, err := Apply(context.Background(), []Item{{Source: src, Dest: dest, Mode: 0o600}}, dec)
	if err != nil || !rep.Changed() {
		t.Fatalf("%v %+v", err, rep)
	}
	if !contains(rep.Values, "real-sops-secret") {
		t.Fatalf("values %q", rep.Values)
	}
	rep, err = Check(context.Background(), []Item{{Source: src, Dest: dest, Mode: 0o600}}, dec)
	if err != nil || rep.Changed() {
		t.Fatalf("%v %+v", err, rep)
	}
}
