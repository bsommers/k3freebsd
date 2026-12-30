package oci

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

const (
	whiteoutPrefix = ".wh."
	opaqueWhiteout = ".wh..wh..opq"
)

// ChainIDs computes OCI image spec ChainIDs for an ordered slice of layer DiffIDs.
func ChainIDs(diffIDs []string) []string {
	if len(diffIDs) == 0 {
		return nil
	}
	out := make([]string, len(diffIDs))
	out[0] = diffIDs[0]
	for i := 1; i < len(diffIDs); i++ {
		sum := sha256.Sum256([]byte(out[i-1] + " " + diffIDs[i]))
		out[i] = "sha256:" + hex.EncodeToString(sum[:])
	}
	return out
}

// ChainID returns the final top-most OCI ChainID for diffIDs, or "" when empty.
func ChainID(diffIDs []string) string {
	ids := ChainIDs(diffIDs)
	if len(ids) == 0 {
		return ""
	}
	return ids[len(ids)-1]
}

func hasDotDotSegment(p string) bool {
	normalized := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func safeJoin(absRoot, rel string) (string, bool, error) {
	if hasDotDotSegment(rel) {
		return "", false, contracts.NewError(contracts.ErrInvalidSpec, "tar entry escapes root: "+rel, nil)
	}
	cleaned := filepath.Clean("/" + strings.ReplaceAll(rel, "\\", "/"))
	trimmed := strings.TrimPrefix(cleaned, "/")
	if trimmed == "" || trimmed == "." {
		return absRoot, true, nil
	}
	target := filepath.Join(absRoot, trimmed)
	relCheck, err := filepath.Rel(absRoot, target)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", false, contracts.NewError(contracts.ErrInvalidSpec, "tar entry escapes root: "+rel, nil)
	}
	return target, false, nil
}

// ensureNoSymlinkPrefix rejects writes that traverse an intermediate symlink inside absRoot.
func ensureNoSymlinkPrefix(absRoot, targetParent string) error {
	rel, err := filepath.Rel(absRoot, targetParent)
	if err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid parent path", err)
	}
	if rel == "." {
		return nil
	}
	cur := absRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return contracts.NewError(contracts.ErrInvalidSpec, "tar entry traverses symlink: "+cur, nil)
		}
	}
	return nil
}

func validateSymlinkTarget(absRoot, linkPath, linkTarget string) error {
	if linkTarget == "" {
		return contracts.NewError(contracts.ErrInvalidSpec, "empty symlink target", nil)
	}
	normTarget := strings.ReplaceAll(linkTarget, "\\", "/")
	if filepath.IsAbs(linkTarget) || strings.HasPrefix(normTarget, "/") {
		// In OCI rootfs layers, absolute symlinks (e.g. /usr/share/misc/termcap) resolve
		// relative to the container root; reject only if dot-dot traversal escapes absRoot.
		if hasDotDotSegment(normTarget) {
			return contracts.NewError(contracts.ErrInvalidSpec, "absolute symlink target escapes root: "+linkTarget, nil)
		}
		return nil
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(linkPath), normTarget))
	relCheck, err := filepath.Rel(absRoot, resolved)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return contracts.NewError(contracts.ErrInvalidSpec, "symlink target escapes root: "+linkTarget, nil)
	}
	return nil
}

// ApplyLayerTar extracts an uncompressed OCI tar layer into destDir, processing OCI
// .wh.<name> and .wh..wh..opq whiteouts while blocking path/symlink/hardlink escapes.
func ApplyLayerTar(destDir string, layerReader io.Reader) error {
	absRoot, err := filepath.Abs(destDir)
	if err != nil {
		return contracts.NewError(contracts.ErrStorageSetup, "resolve destination dir failed", err)
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return contracts.NewError(contracts.ErrStorageSetup, "create destination dir failed", err)
	}

	tr := tar.NewReader(layerReader)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "corrupt layer tar", err)
		}
		target, isRoot, err := safeJoin(absRoot, hdr.Name)
		if err != nil {
			return err
		}
		if isRoot {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return contracts.NewError(contracts.ErrInvalidSpec, "non-directory entry targeting root: "+hdr.Name, nil)
		}

		base := filepath.Base(target)
		parent := filepath.Dir(target)
		if err := ensureNoSymlinkPrefix(absRoot, parent); err != nil {
			return err
		}

		if base == opaqueWhiteout {
			entries, readErr := os.ReadDir(parent)
			if readErr == nil {
				for _, e := range entries {
					_ = os.RemoveAll(filepath.Join(parent, e.Name()))
				}
			}
			continue
		}
		if strings.HasPrefix(base, whiteoutPrefix) {
			victimName := strings.TrimPrefix(base, whiteoutPrefix)
			if victimName == "" || victimName == "." || victimName == ".." || strings.ContainsAny(victimName, `/\`) {
				return contracts.NewError(contracts.ErrInvalidSpec, "invalid whiteout entry: "+hdr.Name, nil)
			}
			_ = os.RemoveAll(filepath.Join(parent, victimName))
			continue
		}

		if err := os.MkdirAll(parent, 0o755); err != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "mkdir parent failed", err)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, lerr := os.Lstat(target); lerr == nil && !fi.IsDir() {
				_ = os.RemoveAll(target)
			}
			mode := os.FileMode(hdr.Mode)&0o7777 | 0o700
			if err := os.MkdirAll(target, mode); err != nil {
				return contracts.NewError(contracts.ErrStorageSetup, "mkdir target failed", err)
			}
		case tar.TypeReg, tar.TypeRegA:
			_ = os.RemoveAll(target)
			mode := os.FileMode(hdr.Mode) & 0o7777
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return contracts.NewError(contracts.ErrStorageSetup, "open file failed", err)
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return contracts.NewError(contracts.ErrStorageSetup, "write file failed", err)
			}
			if err := f.Close(); err != nil {
				return contracts.NewError(contracts.ErrStorageSetup, "close file failed", err)
			}
		case tar.TypeSymlink:
			if err := validateSymlinkTarget(absRoot, target, hdr.Linkname); err != nil {
				return err
			}
			_ = os.RemoveAll(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return contracts.NewError(contracts.ErrStorageSetup, "symlink failed", err)
			}
		case tar.TypeLink:
			linkTarget, linkIsRoot, err := safeJoin(absRoot, hdr.Linkname)
			if err != nil || linkIsRoot {
				return contracts.NewError(contracts.ErrInvalidSpec, "hardlink target escapes root: "+hdr.Linkname, err)
			}
			if err := ensureNoSymlinkPrefix(absRoot, filepath.Dir(linkTarget)); err != nil {
				return err
			}
			_ = os.RemoveAll(target)
			if err := os.Link(linkTarget, target); err != nil {
				return contracts.NewError(contracts.ErrStorageSetup, "hardlink failed", err)
			}
		}
	}
}
