//go:build windows

package session

import (
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

// openArchiveFile creates a delete-on-close file directly to avoid the
// close-and-reopen race with antivirus scanners. If the directory or policy
// rejects DELETE_ON_CLOSE, it falls back to a regular temp file removed on close.
func openArchiveFile(dir string) (*os.File, string, error) {
	base := dir
	if base == "" {
		base = os.TempDir()
	}
	name := filepath.Join(base, "cereals-session-"+uuid.NewString()+".log")
	if filename, err := windows.UTF16PtrFromString(name); err == nil {
		handle, err := windows.CreateFile(
			filename,
			windows.GENERIC_READ|windows.GENERIC_WRITE|windows.DELETE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil,
			windows.CREATE_NEW,
			windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE,
			0,
		)
		if err == nil {
			return os.NewFile(uintptr(handle), name), "", nil
		}
	}
	file, err := os.CreateTemp(dir, "cereals-session-*.log")
	if err != nil {
		return nil, "", err
	}
	return file, file.Name(), nil
}
