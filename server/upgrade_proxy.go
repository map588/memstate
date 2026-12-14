package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// The MCP proxy part of memstated upgrade. The install scripts (install.sh,
// install.ps1) put the daemon at <root>/server/memstated and unpack the
// proxy bundle into <root>: client/ (the proxy with its node_modules),
// skill/, skill-rectify/, hooks/ and configure-claude-hook.py. Before
// 2026-12-12 the upgrade replaced only the daemon, and such an install ran
// a new daemon with an old proxy until someone ran the script again.

// proxyBundleAsset is the release asset that holds the proxy. The name must
// agree with the release target of the Makefile and the install scripts.
const proxyBundleAsset = "memstate-mcp.tar.gz"

// maxBundleBytes caps the unpacked size of the bundle. The bundle of
// v0.13.0 unpacks to about 15 MB.
const maxBundleBytes = 512 << 20

// installRoot returns the root of an install by script for the daemon at
// exePath, or "" when the daemon is not part of one. A source checkout has
// server/memstated and client/dist/index.js too, but it builds its proxy
// from client/src, so an upgrade must not write into it. With make install
// the daemon is in GOBIN and the proxy is an npm link to the checkout.
func installRoot(exePath string) string {
	server := filepath.Dir(exePath)
	if filepath.Base(server) != "server" {
		return ""
	}
	root := filepath.Dir(server)
	if _, err := os.Stat(filepath.Join(root, "client", "dist", "index.js")); err != nil {
		return ""
	}
	if _, err := os.Stat(filepath.Join(root, "client", "src")); err == nil {
		return ""
	}
	return root
}

// proxyVersion returns the version in client/package.json below root, or
// "" when the file cannot be read.
func proxyVersion(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "client", "package.json"))
	if err != nil {
		return ""
	}
	var pkg struct{ Version string }
	if json.Unmarshal(b, &pkg) != nil {
		return ""
	}
	return pkg.Version
}

// upgradeTargets says which parts an upgrade to latest replaces: the
// daemon when it is older, and the proxy of an install root when it is
// older. The two are checked apart, because an upgrade before 2026-12-12
// replaced the daemon only and left an old proxy behind. A proxy version
// that cannot be read counts as old.
func upgradeTargets(latest, daemon, proxy string, hasRoot bool) (bool, bool) {
	return versionNewer(latest, daemon), hasRoot && versionNewer(latest, proxy)
}

// upgradeProxy downloads the bundle of rel, checks it against the checksum
// list of rel, unpacks it next to root and moves its entries into root.
// When it returns an error, root holds the old install.
func upgradeProxy(rel *ghRelease, root string) error {
	tmp := filepath.Join(root, proxyBundleAsset+".download")
	if err := downloadRelease(rel, proxyBundleAsset, tmp); err != nil {
		return err
	}
	defer os.Remove(tmp)
	staged := filepath.Join(root, ".upgrade-"+rel.TagName)
	_ = os.RemoveAll(staged) // the leftover of a run that was stopped
	if err := extractBundle(tmp, staged); err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	if _, err := os.Stat(filepath.Join(staged, "client", "dist", "index.js")); err != nil {
		return fmt.Errorf("%s of %s has no client/dist/index.js", proxyBundleAsset, rel.TagName)
	}
	return installBundle(staged, root)
}

// extractBundle unpacks the gzip tar at src into dir, which it makes. It
// refuses an entry whose name leaves dir and each entry that is not a
// directory or a regular file: the release target builds the bundle with
// --no-bin-links, so a link in it is not ours. When it returns an error,
// dir does not exist.
func extractBundle(src, dir string) (err error) {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%s: %w", proxyBundleAsset, err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	tr := tar.NewReader(gz)
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", proxyBundleAsset, err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name == "." {
			continue
		}
		if path.IsAbs(h.Name) || strings.HasPrefix(name, "/") || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("%s: entry %q is outside the bundle", proxyBundleAsset, h.Name)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			total += h.Size
			if total > maxBundleBytes {
				return fmt.Errorf("%s: unpacks to more than %d bytes", proxyBundleAsset, int64(maxBundleBytes))
			}
			if err := writeBundleFile(target, tr, h); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s: entry %q is not a file or a directory", proxyBundleAsset, h.Name)
		}
	}
}

// writeBundleFile writes one regular file of the bundle. It keeps the
// execute bits of the entry, because client/dist/index.js is run through
// the memstate-mcp link.
func writeBundleFile(target string, r io.Reader, h *tar.Header) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(h.Mode)&0o755|0o644)
	if err != nil {
		return err
	}
	_, cpErr := io.CopyN(out, r, h.Size)
	if err := out.Close(); cpErr == nil {
		cpErr = err
	}
	return cpErr
}

// moveEntry renames a file or a directory. Tests replace it to make a move
// fail.
var moveEntry = os.Rename

// installBundle moves each top-level entry of staged into root, as the
// install scripts do. Each old entry goes aside first and comes back when
// a later move fails: Windows refuses to move a directory with a file that
// a running proxy holds open. Entries of root that the bundle does not
// hold, such as server/, stay.
func installBundle(staged, root string) error {
	entries, err := os.ReadDir(staged)
	if err != nil {
		return err
	}
	type swap struct{ target, aside string }
	var done []swap
	// putBack moves an old entry back, and gives the entry that stays aside
	// when the move fails: the user must then learn that the install is
	// incomplete, not get the error of the first move only.
	var lost []string
	putBack := func(s swap) {
		if s.aside == "" {
			return
		}
		if err := moveEntry(s.aside, s.target); err != nil {
			lost = append(lost, fmt.Sprintf("%s (at %s: %v)", s.target, s.aside, err))
		}
	}
	rollback := func(cause error) error {
		for i := len(done) - 1; i >= 0; i-- {
			_ = os.RemoveAll(done[i].target)
			putBack(done[i])
		}
		if len(lost) == 0 {
			return cause
		}
		return fmt.Errorf("%w; the rollback failed, and these old entries are not in place: %s. Run the install script again to repair the install",
			cause, strings.Join(lost, "; "))
	}
	for _, e := range entries {
		target := filepath.Join(root, e.Name())
		s := swap{target: target}
		if _, err := os.Lstat(target); err == nil {
			s.aside = target + ".old"
			_ = os.RemoveAll(s.aside)
			if err := moveEntry(target, s.aside); err != nil {
				return rollback(fmt.Errorf("cannot replace %s: %w; close the programs that use memstate (your MCP clients) and run the upgrade again", target, err))
			}
		}
		if err := moveEntry(filepath.Join(staged, e.Name()), target); err != nil {
			putBack(s)
			return rollback(fmt.Errorf("cannot install %s: %w", target, err))
		}
		done = append(done, s)
	}
	for _, s := range done {
		if s.aside != "" {
			_ = os.RemoveAll(s.aside) // Windows can refuse while a file is open; harmless leftover
		}
	}
	return nil
}
