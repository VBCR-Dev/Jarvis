//go:build windows

package app

import (
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// requireOwnerOnly checks what Jarvis does on Windows, which has no mode bits:
// the file takes the access list of its folder, so nobody but its owner and the
// accounts the folder admits can open it. Jarvis sets no access list of its
// own, so a product root that other accounts can read has private files that
// they can read too.
func requireOwnerOnly(t *testing.T, path string) {
	t.Helper()
	owner, file := accessList(t, path)
	_, folder := accessList(t, filepath.Dir(path))
	for sid := range file {
		if sid != owner && !folder[sid] {
			t.Fatalf("%s admits %s, which its folder does not", path, sid)
		}
	}
}

// accessList is the owner of path and the accounts its access list admits.
func accessList(t *testing.T, path string) (string, map[string]bool) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		t.Fatalf("%s has no access list, so everyone can open it (%v)", path, err)
	}
	admits := map[string]bool{}
	for i := range uint32(acl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE {
			admits[(*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()] = true
		}
	}
	return owner.String(), admits
}
