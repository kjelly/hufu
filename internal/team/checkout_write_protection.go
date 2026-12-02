package team

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// File identities protect pre-existing work through filesystem aliases, even
// when a writable path has a different spelling than the Git inventory.
type checkoutWriteProtection struct {
	files       []os.FileInfo
	directories []os.FileInfo
}

func (b *runInputCheckout) bindWriteProtection(ctx context.Context, gitControls []string) error {
	ctx, cancel := context.WithTimeout(ctx, checkoutFingerprintTimeout)
	defer cancel()
	root, err := os.OpenRoot(b.dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	for path := range b.untracked {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := b.writeProtection.add(root, filepath.FromSlash(path), false); err != nil {
			return fmt.Errorf("protect pre-existing checkout path %q: %w", path, err)
		}
	}
	if err := b.writeProtection.add(root, ".git", false); err != nil {
		return err
	}
	for _, path := range gitControls {
		if err := b.writeProtection.add(root, filepath.FromSlash(path), false); err != nil {
			return err
		}
	}
	// Existing ignored files must also be protected through hardlinks.
	ignored, err := checkoutGitOutput(ctx, b.dir, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return err
	}
	for path := range strings.SplitSeq(strings.TrimSuffix(ignored, "\x00"), "\x00") {
		if err := ctx.Err(); err != nil {
			return err
		}
		if path != "" {
			if err := b.writeProtection.add(root, filepath.FromSlash(path), true); err != nil {
				return fmt.Errorf("protect ignored checkout path %q: %w", path, err)
			}
		}
	}
	if b.workspace == "" {
		return nil
	}
	control, err := os.OpenRoot(b.workspace)
	if err != nil {
		return err
	}
	defer func() { _ = control.Close() }()
	for _, name := range checkoutControlNames(b.team) {
		if err := b.writeProtection.add(control, name, true); err != nil {
			return err
		}
	}
	return nil
}

func (p *checkoutWriteProtection) add(root *os.Root, path string, optional bool) error {
	info, err := root.Lstat(path)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		p.directories = append(p.directories, info)
	} else {
		p.files = append(p.files, info)
	}
	return nil
}

func (p checkoutWriteProtection) permitsPath(ctx context.Context, project, path string) bool {
	root, err := os.OpenRoot(project)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(path)
	if !permitsCheckoutIdentity(p.files, info, err) {
		return false
	}
	if err == nil && !hasExactCheckoutEntry(ctx, root, path) {
		return false
	}
	for ancestor := filepath.Dir(path); ancestor != "."; ancestor = filepath.Dir(ancestor) {
		info, err := root.Lstat(ancestor)
		if !permitsCheckoutIdentity(p.directories, info, err) {
			return false
		}
		if err == nil && (!info.IsDir() || !hasExactCheckoutEntry(ctx, root, ancestor)) {
			return false
		}
	}
	return true
}

// Git ignore rules evaluate path spellings. Require existing components to
// use the directory entry names that Git will actually encounter.
func hasExactCheckoutEntry(ctx context.Context, root *os.Root, path string) bool {
	parent, err := root.Open(filepath.Dir(path))
	if err != nil {
		return false
	}
	defer func() { _ = parent.Close() }()
	name := filepath.Base(path)
	for ctx.Err() == nil {
		names, err := parent.Readdirnames(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return false
		}
		if slices.Contains(names, name) {
			return true
		}
		if errors.Is(err, io.EOF) {
			return false
		}
	}
	return false
}

func permitsCheckoutIdentity(protected []os.FileInfo, info os.FileInfo, err error) bool {
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return !slices.ContainsFunc(protected, func(entry os.FileInfo) bool { return os.SameFile(entry, info) })
}

func isCheckoutGitControlPath(path string) bool {
	base := filepath.Base(path)
	return strings.EqualFold(base, ".gitignore") || strings.EqualFold(base, ".gitattributes") ||
		slices.ContainsFunc(strings.Split(filepath.ToSlash(path), "/"), func(part string) bool {
			return strings.EqualFold(part, ".git")
		})
}
