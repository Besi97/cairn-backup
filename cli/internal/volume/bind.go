package volume

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// BindDirectory checks every component, not just the final directory. It does
// not lock the path against replacement; operators must coordinate changes.
func BindDirectory(name string) error {
	return bindPath(name, true)
}

func bindPath(name string, directory bool) error {
	if !filepath.IsAbs(name) || strings.ContainsAny(name, ",\x00\n\r") {
		return errors.New("bind source must be an absolute directory path without comma, NUL or newline")
	}
	current := string(filepath.Separator)
	components := strings.Split(name, string(filepath.Separator))
	for i, component := range components {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return errors.New("bind source path must exist and be accessible")
		}
		if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && (directory || i != len(components)-1)) {
			return errors.New("bind source components must be directories, not symlinks")
		}
	}
	return nil
}

// Overlap compares whole path components in either direction.
func Overlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	contains := func(parent, child string) bool {
		return parent == child || parent == "/" || strings.HasPrefix(child, parent+"/")
	}
	return filepath.IsAbs(a) && filepath.IsAbs(b) && (contains(a, b) || contains(b, a))
}
