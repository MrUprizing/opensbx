package transfer

import "os"

// Stage creates a private temporary file. Unlink it immediately where possible
// so an interrupted transfer cannot leave project data behind after a crash.
func Stage(pattern string) (*os.File, func(), error) {
	file, err := os.CreateTemp("", pattern)
	if err != nil {
		return nil, nil, err
	}
	unlinked := os.Remove(file.Name()) == nil
	return file, func() {
		file.Close()
		if !unlinked {
			os.Remove(file.Name())
		}
	}, nil
}
