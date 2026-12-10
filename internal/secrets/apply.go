package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Item is one secret to install.
type Item struct {
	Source string      // resolved path of the encrypted file
	Dest   string      // absolute destination path
	Mode   os.FileMode // permission bits
	Owner  string      // optional "user" or "user:group"
}

// Reason says why an item differs from what is on disk.
type Reason string

const (
	ReasonMissing Reason = "missing"
	ReasonContent Reason = "content differs"
	ReasonMode    Reason = "mode differs"
	ReasonOwner   Reason = "owner differs"
	ReasonType    Reason = "not a regular file"
)

// ItemResult is the outcome for one item.
type ItemResult struct {
	Dest string
	// Changed is true when the destination was rewritten or fixed (Apply), or
	// would need it (Check). Reasons lists what differed.
	Changed bool
	Reasons []Reason
}

// Report is the outcome of Apply or Check.
type Report struct {
	Items []ItemResult
	// Values are the decrypted values worth redacting (see Values), deduplicated
	// and sorted longest first. It is filled even when an error stops the run.
	Values []string
}

// Changed reports whether any item changed (Apply) or drifted (Check).
func (r Report) Changed() bool {
	for _, it := range r.Items {
		if it.Changed {
			return true
		}
	}
	return false
}

// Apply decrypts every item and writes the ones that differ from disk. A
// file is rewritten atomically (temp file in the destination directory, fsync,
// rename, fsync of the directory). When the content is equal but mode or owner
// differ, only those are fixed in place. The destination directory must
// already exist. Processing stops at the first error; the report covers what
// was done before it. Plaintext is never logged or put in errors.
func Apply(ctx context.Context, items []Item, dec Decryptor) (Report, error) {
	return run(ctx, items, dec, true)
}

// Check does what Apply does without writing anything.
func Check(ctx context.Context, items []Item, dec Decryptor) (Report, error) {
	return run(ctx, items, dec, false)
}

func run(ctx context.Context, items []Item, dec Decryptor, write bool) (Report, error) {
	var rep Report
	seen := map[string]struct{}{}
	collect := func(f Format, plain []byte) {
		for _, v := range Values(f, plain) {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				rep.Values = append(rep.Values, v)
			}
		}
	}
	finish := func() Report {
		sort.SliceStable(rep.Values, func(i, j int) bool { return len(rep.Values[i]) > len(rep.Values[j]) })
		return rep
	}
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return finish(), err
		}
		if !filepath.IsAbs(it.Dest) {
			return finish(), fmt.Errorf("secret dest %q is not absolute", it.Dest)
		}
		plain, err := dec.Decrypt(ctx, it.Source)
		if err != nil {
			return finish(), err
		}
		collect(FormatForPath(it.Source), plain)

		reasons, err := compare(it, plain)
		if err != nil {
			return finish(), err
		}
		res := ItemResult{Dest: it.Dest, Changed: len(reasons) > 0, Reasons: reasons}
		if write && len(reasons) > 0 {
			if err := install(it, plain, reasons); err != nil {
				return finish(), fmt.Errorf("install %s: %w", it.Dest, err)
			}
		}
		rep.Items = append(rep.Items, res)
	}
	return finish(), nil
}

// compare lists the differences between the desired item and the disk.
func compare(it Item, plain []byte) ([]Reason, error) {
	fi, err := os.Lstat(it.Dest)
	if errors.Is(err, fs.ErrNotExist) {
		return []Reason{ReasonMissing}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", it.Dest, err)
	}
	if !fi.Mode().IsRegular() {
		return []Reason{ReasonType}, nil
	}
	var reasons []Reason
	cur, err := os.ReadFile(it.Dest)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", it.Dest, err)
	}
	if !bytes.Equal(cur, plain) {
		reasons = append(reasons, ReasonContent)
	}
	if fi.Mode().Perm() != it.Mode.Perm() {
		reasons = append(reasons, ReasonMode)
	}
	if it.Owner != "" {
		uid, gid, err := lookupOwner(it.Owner)
		if err != nil {
			return nil, err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			if int(st.Uid) != uid || (gid >= 0 && int(st.Gid) != gid) {
				reasons = append(reasons, ReasonOwner)
			}
		}
	}
	return reasons, nil
}

func hasReason(rs []Reason, r Reason) bool {
	for _, x := range rs {
		if x == r {
			return true
		}
	}
	return false
}

func install(it Item, plain []byte, reasons []Reason) error {
	// Metadata-only fix: content is already right, do not rewrite it.
	if !hasReason(reasons, ReasonMissing) && !hasReason(reasons, ReasonContent) && !hasReason(reasons, ReasonType) {
		if hasReason(reasons, ReasonMode) {
			if err := os.Chmod(it.Dest, it.Mode.Perm()); err != nil {
				return err
			}
		}
		if hasReason(reasons, ReasonOwner) {
			return chown(it.Dest, it.Owner)
		}
		return nil
	}
	dir := filepath.Dir(it.Dest)
	tmp, err := os.CreateTemp(dir, ".quayside-secret-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(plain); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Chmod(it.Mode.Perm()); err != nil {
		return err
	}
	if it.Owner != "" {
		uid, gid, err := lookupOwner(it.Owner)
		if err != nil {
			return err
		}
		if err := tmp.Chown(uid, gid); err != nil {
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, it.Dest); err != nil {
		return err
	}
	ok = true
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func chown(path, owner string) error {
	uid, gid, err := lookupOwner(owner)
	if err != nil {
		return err
	}
	return os.Chown(path, uid, gid)
}

// lookupOwner resolves "user" or "user:group" (names or numeric ids). gid is
// -1 (leave unchanged) when no group is given.
func lookupOwner(owner string) (uid, gid int, err error) {
	userPart, groupPart, hasGroup := strings.Cut(owner, ":")
	u, err := user.Lookup(userPart)
	if err != nil {
		if _, numErr := strconv.Atoi(userPart); numErr != nil {
			return 0, 0, fmt.Errorf("owner %q: %w", owner, err)
		}
		u, err = user.LookupId(userPart)
		if err != nil {
			return 0, 0, fmt.Errorf("owner %q: %w", owner, err)
		}
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid = -1
	if hasGroup && groupPart != "" {
		g, err := user.LookupGroup(groupPart)
		if err != nil {
			if _, numErr := strconv.Atoi(groupPart); numErr != nil {
				return 0, 0, fmt.Errorf("owner %q: %w", owner, err)
			}
			g, err = user.LookupGroupId(groupPart)
			if err != nil {
				return 0, 0, fmt.Errorf("owner %q: %w", owner, err)
			}
		}
		gid, _ = strconv.Atoi(g.Gid)
	}
	return uid, gid, nil
}
