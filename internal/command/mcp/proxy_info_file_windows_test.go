package mcp

import (
	"os"
	"testing"
)

func TestValidateInspectorProxyInfoPermissionsRejectsInheritedDACL(t *testing.T) {
	file, err := os.CreateTemp("", inspectorProxyInfoFilePrefix+"*")
	if err != nil {
		t.Fatal(err)
	}
	path := file.Name()
	defer os.Remove(path)
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if err := validateInspectorProxyInfoPermissions(opened, info); err == nil {
		t.Fatal("inherited DACL accepted")
	}
}
