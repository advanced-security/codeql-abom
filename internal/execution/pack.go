package execution

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/regular"
)

const (
	// packLimit bounds the operator's pack, which is source, and databaseLimit one test's database.
	packLimit     = 64 << 20
	databaseLimit = 512 << 20
	// entryCost is what each entry of an archive costs against its bound beside its bytes: an archive of
	// empty entries holds nothing, and costs a file each.
	entryCost = 4 << 10
)

var epoch = time.Unix(0, 0).UTC()

// leaving is what a run writes beside a test, or a cache, which a run never reads as input.
func leaving(d fs.DirEntry) bool {
	if d.IsDir() {
		return d.Name() == ".codeql" || d.Name() == ".git" || strings.HasSuffix(d.Name(), databaseSuffix)
	}
	return strings.HasSuffix(d.Name(), actualSuffix)
}

// errNotRegular is an entry of a pack that is neither a directory nor a regular file, such as a link or
// a pipe, which nothing here reads through.
var errNotRegular = errors.New("is not a regular file, and a test run reads nothing else")

// packFiles are the directories and regular files under dir within pack, by slash path, less what a
// run leaves and the caches below dir. Anything else is refused where strict, and left out otherwise.
func packFiles(pack *os.Root, dir string, strict bool) (dirs, files []string, err error) {
	err = fs.WalkDir(pack.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case p != dir && leaving(d) && d.IsDir():
			return fs.SkipDir
		case p != dir && leaving(d):
		case d.IsDir():
			dirs = append(dirs, p)
		case d.Type().IsRegular():
			files = append(files, p)
		case strict:
			return fmt.Errorf("%s %w", p, errNotRegular)
		}
		return nil
	})
	return dirs, files, err
}

// packBundle is the pack under root as a .tar.gz, in path order with fixed ownership and time, less
// what a run leaves: the worker builds its own.
func packBundle(root string) ([]byte, error) {
	pack, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = pack.Close() }()
	_, files, err := packFiles(pack, ".", false)
	if err != nil {
		return nil, err
	}
	return archiveIn(pack, ".", files, packLimit)
}

// archiveIn is the files under dir within pack, slash paths, as a .tar.gz named relative to dir, each
// read through no link and from nothing but a regular file.
func archiveIn(pack *os.Root, dir string, files []string, limit int64) ([]byte, error) {
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = strings.TrimPrefix(f, dir+"/")
	}
	what := dir
	if dir == "." {
		what = filepath.Base(pack.Name())
	}
	return archive(what, names, func(i int, left int64) ([]byte, error) { return regular.ReadIn(pack, files[i], left) }, limit)
}

// archive is names, each read by read with what is left of limit, as a .tar.gz in that order with
// fixed ownership and time; what is what an error calls it.
func archive(what string, names []string, read func(i int, left int64) ([]byte, error), limit int64) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	var size int64
	for i, name := range names {
		size += entryCost
		var body []byte
		var err error
		if size <= limit {
			body, err = read(i, limit-size)
		}
		if err != nil {
			return nil, err
		}
		if size += int64(len(body)); size > limit {
			return nil, fmt.Errorf("%s holds more than %d MB", what, limit>>20)
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644,
			Size: int64(len(body)), ModTime: epoch, Format: tar.FormatPAX}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(body); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// untarGz writes an archive's regular files under dir, refusing any name that would land outside it,
// and any link already in dir that would lead out of it, as the agent's share of a session's can hold.
func untarGz(body []byte, dir string, limit int64) error {
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tr := tar.NewReader(gz)
	var size int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if size += entryCost + max(h.Size, 0); size > limit {
			return fmt.Errorf("the archive holds more than %d MB", limit>>20)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%s is not a regular file", h.Name)
		}
		if !regular.Plain(h.Name) {
			return fmt.Errorf("%q is not a plain relative name", h.Name)
		}
		file := filepath.FromSlash(h.Name)
		if err := root.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		out, err := root.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(tr, h.Size))
		if err := errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
}

// asGranted reports whether the pack under root holds in dirs what bundle, the pack a grant bound, held
// there: no file changed, added or removed since, less what a run leaves.
func asGranted(root string, bundle []byte, dirs []string) (bool, error) {
	granted, err := bundled(bundle, dirs)
	if err != nil {
		return false, err
	}
	pack, err := os.OpenRoot(root)
	if err != nil {
		return false, err
	}
	defer func() { _ = pack.Close() }()
	now := map[string]string{}
	for _, dir := range dirs {
		_, files, err := packFiles(pack, dir, false)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		for _, f := range files {
			body, err := regular.ReadIn(pack, f, packLimit)
			if err != nil {
				return false, err
			}
			now[f] = digest(body)
		}
	}
	return maps.Equal(granted, now), nil
}

// bundled is the digest of each file bundle holds in dirs, by slash path.
func bundled(bundle []byte, dirs []string) (map[string]string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		in := slices.ContainsFunc(dirs, func(d string) bool { return d == "." || strings.HasPrefix(h.Name, d+"/") })
		if h.Typeflag != tar.TypeReg || !in {
			continue
		}
		// Bounded when it was bundled, by packLimit.
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		out[h.Name] = digest(body)
	}
}

// leftIn is the directories a run of tests writes beside: each test directory, and the one
// holding each test file, since the CLI writes a .qlref's output and its directory's database there.
func leftIn(root string, tests []string) []string {
	var dirs []string
	for _, t := range tests {
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(t))); err == nil && !info.IsDir() {
			t = path.Dir(t)
		}
		if !slices.Contains(dirs, t) {
			dirs = append(dirs, t)
		}
	}
	return dirs
}
