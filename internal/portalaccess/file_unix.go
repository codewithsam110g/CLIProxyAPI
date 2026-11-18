//go:build darwin || linux

package portalaccess

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func openProtected(path string, flags int, mode uint32) (*os.File, error) {
	fd, e := unix.Open(path, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW, mode)
	if e != nil {
		return nil, e
	}
	f := os.NewFile(uintptr(fd), path)
	st, e := f.Stat()
	var stat unix.Stat_t
	statErr := unix.Fstat(fd, &stat)
	if e != nil || statErr != nil || int(stat.Uid) != os.Geteuid() || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
		f.Close()
		return nil, ErrUnavailable
	}
	return f, nil
}
func lockStore(path string) (*os.File, error) {
	f, e := openProtected(path, unix.O_CREAT|unix.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); e != nil {
		f.Close()
		return nil, e
	}
	if _, e = os.Lstat(strings.TrimSuffix(path, ".lock") + ".pending"); e == nil || !errors.Is(e, os.ErrNotExist) {
		f.Close()
		return nil, ErrUnavailable
	}
	return f, nil
}
func checkLock(f *os.File, path string) error {
	if f == nil {
		return ErrUnavailable
	}
	opened, err := f.Stat()
	if err != nil {
		return ErrUnavailable
	}
	current, err := os.Lstat(path)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(opened, current) {
		return ErrUnavailable
	}
	if _, err = os.Lstat(strings.TrimSuffix(path, ".lock") + ".pending"); err == nil || !errors.Is(err, os.ErrNotExist) {
		return ErrUnavailable
	}
	return nil
}
func syncDir(dir string) error {
	d, e := os.Open(dir)
	if e != nil {
		return e
	}
	e = d.Sync()
	if closeErr := d.Close(); e == nil {
		e = closeErr
	}
	return e
}
func readProtected(path string, limit int) ([]byte, error) {
	f, e := openProtected(path, unix.O_RDONLY, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if e == nil && len(b) > limit {
		return nil, ErrUnavailable
	}
	return b, e
}
func writeProtected(path string, b []byte) error {
	if f, e := openProtected(path, unix.O_RDONLY, 0); e == nil {
		f.Close()
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	dir := filepath.Dir(path)
	marker := path + ".pending"
	m, e := openProtected(marker, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return e
	}
	e = m.Sync()
	if closeErr := m.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	if e = syncDir(dir); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".portal-access-*")
	if e != nil {
		return e
	}
	name := f.Name()
	defer os.Remove(name)
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(b)
	}
	if e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	if e = os.Rename(name, path); e != nil {
		return e
	}
	if e = syncDir(dir); e != nil {
		return e
	}
	if e = os.Remove(marker); e != nil {
		return e
	}
	return syncDir(dir)
}
