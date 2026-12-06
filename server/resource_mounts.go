package main

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const mountStageDirectory = ".personal-drive-mount-stage"

// openWriteStage returns an owned descriptor. Legacy preparations and writes
// on the data filesystem use the global stage.
func (s *fileStorage) openWriteStage(resource, device string) (*os.File, error) {
	stagingDevice, _, err := directoryIdentity(s.staging)
	if err != nil {
		return nil, err
	}
	if resource != "" && device == "" {
		root, err := s.openWorkingDirectory(resourceRoot(resource))
		if err == nil {
			device, _, err = directoryIdentity(root)
			root.Close()
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	if device != "" && device != stagingDevice {
		stage, err := s.openMountStage(resource)
		if err != nil {
			return nil, err
		}
		actual, _, err := directoryIdentity(stage)
		if err != nil || actual != device {
			stage.Close()
			return nil, errSourceChanged
		}
		return stage, nil
	}
	return openDataDirectory(s.staging, ".")
}

func (s *fileStorage) openResourceRoot(target string) (*os.File, string, error) {
	parts := strings.SplitN(target, "/", 3)
	if len(parts) < 2 || (parts[0] != "shared" && parts[0] != "users") ||
		parts[1] == "" || parts[1] == "." || parts[1] == ".." {
		return nil, "", fs.ErrInvalid
	}
	parent, err := openDataDirectory(s.data, parts[0])
	if err != nil {
		return nil, "", err
	}
	defer parent.Close()
	fd, err := unix.Openat2(int(parent.Fd()), parts[1], &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, "", err
	}
	relative := "."
	if len(parts) == 3 {
		relative = parts[2]
	}
	return os.NewFile(uintptr(fd), parts[1]), relative, nil
}

func (s *fileStorage) openWorkingDirectory(target string) (*os.File, error) {
	root, relative, err := s.openResourceRoot(target)
	if err != nil {
		return nil, err
	}
	if relative == "." {
		return root, nil
	}
	defer root.Close()
	return openDataDirectory(root, relative)
}

func (s *fileStorage) openWorkingSource(target string) (*os.File, unix.Stat_t, error) {
	root, relative, err := s.openResourceRoot(target)
	if err != nil {
		return nil, unix.Stat_t{}, err
	}
	defer root.Close()
	scope := fileStorage{data: root}
	return scope.openSource(relative)
}

func (s *fileStorage) openMountStage(resource string) (*os.File, error) {
	root, err := s.openWorkingDirectory(resourceRoot(resource))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := unix.Mkdirat(int(root.Fd()), mountStageDirectory, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	dir, err := openDataDirectory(root, mountStageDirectory)
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &stat); err != nil {
		dir.Close()
		return nil, err
	}
	if stat.Mode&0777 != 0700 || int(stat.Uid) != os.Geteuid() {
		dir.Close()
		return nil, errors.New("resource staging directory is not private")
	}
	if err := root.Sync(); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}
