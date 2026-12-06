package main

import (
	"errors"
	"io/fs"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func personalOwner(resource string) (int64, bool) {
	raw, personal := strings.CutPrefix(resource, "personal:")
	if !personal {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0 && strconv.FormatInt(id, 10) == raw
}

func validStorageResource(resource string) bool {
	_, personal := personalOwner(resource)
	return personal || validUsername.MatchString(resource)
}

func resourceRoot(resource string) string {
	if id, personal := personalOwner(resource); personal {
		return "users/" + strconv.FormatInt(id, 10)
	}
	return "shared/" + resource
}

func (s *fileStorage) ensurePersonalRoot(resource string) error {
	id, personal := personalOwner(resource)
	if !personal {
		return nil
	}
	if err := unix.Mkdirat(int(s.data.Fd()), "users", 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	base, err := openDataDirectory(s.data, "users")
	if err != nil {
		return err
	}
	defer base.Close()
	name := strconv.FormatInt(id, 10)
	if err := unix.Mkdirat(int(base.Fd()), name, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	root, err := openDataDirectory(base, name)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := base.Sync(); err != nil {
		return err
	}
	return s.data.Sync()
}
