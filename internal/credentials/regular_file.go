package credentials

import (
	"errors"
	"io"
	"os"
	"syscall"
)

const nonblockingRead = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_CLOEXEC

// readRegularFile follows symlinks, subject to root's confinement when set.
// Check the opened descriptor rather than the path, which could be replaced.
func readRegularFile(root *os.Root, name string) ([]byte, error) {
	var file *os.File
	var err error
	if root == nil {
		file, err = os.OpenFile(name, nonblockingRead, 0) // #nosec G304 -- Paths come from trusted workload configuration.
	} else {
		file, err = root.OpenFile(name, nonblockingRead, 0)
	}
	if err != nil {
		return nil, err // Preserve the PathError for os.IsNotExist callers.
	}
	defer func() { _ = file.Close() }()
	if err := requireRegularFile(file); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

func requireRegularFile(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return &os.PathError{Op: "stat", Path: file.Name(), Err: errors.New("not a regular file")}
	}
	return nil
}
