package statics

import "os"

func openStaticFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
