package repairbackup

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestPrivateBackupRejectsAdditionalGrants(t *testing.T) {
	owner, err := ownerOnly()
	if err != nil {
		t.Fatal(err)
	}
	expanded, err := windows.SecurityDescriptorFromString(owner.String() + "(A;;FR;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	if compareDescriptors(expanded, owner) == nil {
		t.Fatal("read access for Everyone passed the private backup check")
	}
}
