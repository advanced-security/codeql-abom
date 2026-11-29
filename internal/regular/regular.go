// Package regular opens files that a process ABOM does not trust can write: only regular files, and
// never in a way a pipe or a device can hold open.
package regular

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Open opens the regular file at name for reading, following a link as os.Open does, and refuses a
// pipe, a device or a directory without waiting on it.
func Open(name string) (*os.File, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return opened(f, name, nil)
}

// ReadFile is os.ReadFile, through Open.
func ReadFile(name string) ([]byte, error) {
	f, err := Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

// OpenIn opens the regular file at name within root as Open does, refusing a name that is itself a
// link: the root refuses one leading out of it, and follows one within it whatever the flags say.
func OpenIn(root *os.Root, name string) (*os.File, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return opened(f, name, func() (fs.FileInfo, error) { return root.Lstat(name) })
}

// opened keeps f only if it is a regular file and, where there says what name is now, that very file.
func opened(f *os.File, name string, there func() (fs.FileInfo, error)) (*os.File, error) {
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", name)
	}
	if err == nil && there != nil {
		var now fs.FileInfo
		if now, err = there(); err == nil && (!now.Mode().IsRegular() || !os.SameFile(info, now)) {
			err = fmt.Errorf("%s is not a regular file", name)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// Plain reports whether rel is a slash path that names something below where it is relative to.
func Plain(rel string) bool { return rel != "." && fs.ValidPath(rel) }

// Refused is a path a pack does not let out: one outside it, one reached through a link, or one that
// is not a regular file.
type Refused struct {
	Path, Why string
}

func (e *Refused) Error() string { return e.Path + ": " + e.Why }

// Within refuses the slash path rel unless it is a regular file under root reached through no link,
// checking each directory on its way nearest the root first; one that is not there is fs.ErrNotExist.
func Within(root *os.Root, rel string) error {
	if !Plain(rel) {
		return &Refused{Path: rel, Why: "it is outside the pack"}
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		info, err := root.Lstat(filepath.FromSlash(strings.Join(parts[:i+1], "/")))
		last := i == len(parts)-1
		switch {
		case err != nil && !last && !errors.Is(err, fs.ErrNotExist):
			return &Refused{Path: rel, Why: "a directory on its path cannot be read inside the pack, so ABOM does not follow it"}
		case err != nil:
			return err
		case info.Mode()&fs.ModeSymlink != 0 && !last:
			return &Refused{Path: rel, Why: "a directory on its path is a link, and ABOM never follows a link out of the pack"}
		case last && !info.Mode().IsRegular():
			return &Refused{Path: rel, Why: "it is not a regular file, and ABOM never follows a link out of the pack"}
		}
	}
	return nil
}

// ReadIn reads the regular file at slash path rel within root, refusing what Within refuses and one
// longer than limit, and never waiting on a pipe swapped in after the check.
func ReadIn(root *os.Root, rel string, limit int64) ([]byte, error) {
	if err := Within(root, rel); err != nil {
		return nil, err
	}
	f, err := OpenIn(root, filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, &Refused{Path: rel, Why: fmt.Sprintf("it is longer than the %d bytes ABOM reads of one file", limit)}
	}
	return body, nil
}
