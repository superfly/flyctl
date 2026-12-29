package mcp

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func inspectorTempEnv(path string) []string {
	dir := filepath.Dir(path)

	return []string{"TMP=" + dir, "TEMP=" + dir}
}

func validateInspectorProxyInfoPermissions(file *os.File, _ fs.FileInfo) error {
	const fileAllAccess = 0x1f01ff
	path := file.Name()

	descriptor, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	control, _, err := descriptor.Control()
	if err != nil {
		return err
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		return fmt.Errorf("MCP Inspector proxy configuration %q inherits permissions", path)
	}

	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	if dacl == nil || dacl.AceCount != 1 {
		return fmt.Errorf("MCP Inspector proxy configuration %q is not owner-only", path)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		return err
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask != fileAllAccess {
		return fmt.Errorf("MCP Inspector proxy configuration %q has unexpected access permissions", path)
	}

	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	entrySID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !entrySID.Equals(user.User.Sid) {
		return fmt.Errorf("MCP Inspector proxy configuration %q grants access to another user", path)
	}
	owner, _, err := descriptor.Owner()
	if err != nil {
		return err
	}
	if owner == nil || !owner.Equals(user.User.Sid) {
		return fmt.Errorf("MCP Inspector proxy configuration %q is owned by another user", path)
	}

	return nil
}
