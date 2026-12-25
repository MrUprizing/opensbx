package transfer

import (
	"os"
	"syscall"
)

const tarReadFlags = os.O_RDONLY

func checkTarLinks(f *os.File, _, _ os.FileInfo) error {
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &info); err != nil {
		return err
	}
	if info.NumberOfLinks != 1 {
		return invalid("hard links are not allowed")
	}
	return nil
}
