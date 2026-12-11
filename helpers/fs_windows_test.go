package helpers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWriteFileAtomicallyUsesProtectedOwnerOnlyDACL(t *testing.T) {
	const fileAllAccess = 0x1f01ff

	path := filepath.Join(t.TempDir(), "secret.json")
	if err := WriteFileAtomically(path, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	descriptor, err := windows.GetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION,
	)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := descriptor.Control()
	if err != nil {
		t.Fatal(err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatal("file DACL inherits permissions")
	}

	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if dacl == nil {
		t.Fatal("file has no DACL")
	}
	if dacl.AceCount != 1 {
		t.Fatalf("file DACL has %d entries, want one", dacl.AceCount)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask != fileAllAccess {
		t.Fatalf("unexpected access entry: type=%d mask=%#x", ace.Header.AceType, ace.Mask)
	}

	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	entrySID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !entrySID.Equals(user.User.Sid) {
		t.Fatalf("file access granted to %s, want current user %s", entrySID, user.User.Sid)
	}
	owner, _, err := descriptor.Owner()
	if err != nil {
		t.Fatal(err)
	}
	if owner == nil || !owner.Equals(user.User.Sid) {
		t.Fatalf("file owned by %s, want current user %s", owner, user.User.Sid)
	}

	if data, err := os.ReadFile(path); err != nil || string(data) != "secret\n" {
		t.Fatalf("read protected file: data=%q err=%v", data, err)
	}
}

func TestWindowsLongPath(t *testing.T) {
	short := `C:\short\secret.json`
	if got, err := windowsLongPath(short); err != nil || got != short {
		t.Fatalf("short path = %q, %v", got, err)
	}

	long := `C:\` + strings.Repeat("a", 260)
	if got, err := windowsLongPath(long); err != nil || got != `\\?\`+long {
		t.Fatalf("long path = %q, %v", got, err)
	}

	unc := `\\server\share\` + strings.Repeat("a", 260)
	if got, err := windowsLongPath(unc); err != nil || got != `\\?\UNC\server\share\`+strings.Repeat("a", 260) {
		t.Fatalf("UNC path = %q, %v", got, err)
	}
}

func TestWindowsLongPathAccountsForWorkingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 240))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	got, err := windowsLongPath("secret.json")
	if err != nil {
		t.Fatal(err)
	}
	absolute, err := filepath.Abs("secret.json")
	if err != nil {
		t.Fatal(err)
	}
	want := `\\?\` + absolute
	if strings.HasPrefix(absolute, `\\`) {
		want = `\\?\UNC\` + absolute[2:]
	}
	if got != want {
		t.Fatalf("long-CWD path = %q, want %q", got, want)
	}
}
