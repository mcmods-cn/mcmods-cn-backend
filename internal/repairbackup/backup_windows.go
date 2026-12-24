package repairbackup

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

const backupSecurity = windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION

func ownerOnly() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sid := user.User.Sid.String()
	// Protected DACL. Only the current owner has a grant, even if the parent
	// directory grants read access to other users.
	return windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;FA;;;" + sid + ")")
}

func createBackup(path string) (*os.File, error) {
	temporary := filepath.Join(filepath.Dir(path), ".repair-"+rand.Text()+".tmp")
	return createPrivate(temporary)
}
func createPrivate(temporary string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(temporary)
	if err != nil {
		return nil, err
	}
	sd, err := ownerOnly()
	if err != nil {
		return nil, err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: sd}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, &attrs, windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_WRITE_THROUGH, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(handle), temporary)
	// Check the actual handle before writing any bytes. Reject filesystems
	// that did not preserve the requested owner and access list.
	actual, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, backupSecurity)
	if err == nil {
		err = compareDescriptors(actual, sd)
	}
	if err != nil {
		return nil, errors.Join(err, file.Close(), os.Remove(temporary))
	}
	return file, nil
}

func publishBackup(temporary, path string) error {
	from, err := windows.UTF16PtrFromString(temporary)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// Same-directory write-through rename after File.Sync. Do not allow
	// copy/delete or replacement of an existing backup.
	return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

func checkPermissions(file *os.File, _ os.FileInfo) error {
	want, err := ownerOnly()
	if err != nil {
		return err
	}
	actual, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, backupSecurity)
	if err != nil {
		return err
	}
	return compareDescriptors(actual, want)
}

func compareDescriptors(actual, want *windows.SECURITY_DESCRIPTOR) error {
	if expected := want.String(); expected == "" || actual.String() != expected {
		return errors.New("backup lacks an owner-only protected DACL")
	}
	return nil
}
