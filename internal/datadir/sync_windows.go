package datadir

import (
	"os"

	"golang.org/x/sys/windows"
)

// openDirToSync asks for write access, without which Windows refuses to flush. os.OpenFile does not open a
// directory that way.
func openDirToSync(dir string) (*os.File, error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return nil, err
	}

	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

	handle, err := windows.CreateFile(path, windows.GENERIC_WRITE, share, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}

	return os.NewFile(uintptr(handle), dir), nil
}
