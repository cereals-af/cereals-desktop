//go:build !windows

package session

import "os"

// openArchiveFile creates a private temporary file in dir. Unlinking on open
// lets the kernel reclaim it even after an abnormal exit; if the filesystem
// rejects unlinking an open file, the path is returned for cleanup on close.
func openArchiveFile(dir string) (*os.File, string, error) {
	file, err := os.CreateTemp(dir, "cereals-session-*.log")
	if err != nil {
		return nil, "", err
	}
	name := file.Name()
	if err = os.Remove(name); err != nil {
		return file, name, nil
	}
	return file, "", nil
}
