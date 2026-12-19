package httpapi

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Unix permission bits do not describe access on Windows. Create a protected
// owner-only DACL atomically, with inheritance for the staged files.
func logStageDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sid := user.User.Sid.String()
	return windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
}

func newLogStage(root string) (string, error) {
	nonce, err := secureHex(16)
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, "mcmods-sanitized-log-batch-"+nonce)
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	sd, err := logStageDescriptor()
	if err != nil {
		return "", err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: sd}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	if err = windows.CreateDirectory(name, &attrs); err != nil {
		return "", err
	}
	return path, nil
}

func privateLogStage(path string, _ os.FileInfo) bool {
	want, err := logStageDescriptor()
	if err != nil {
		return false
	}
	actual, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	return err == nil && want.String() != "" && actual.String() == want.String()
}
