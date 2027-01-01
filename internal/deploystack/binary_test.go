package deploystack

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"testing"
	"testing/fstest"
)

// Place the section table beyond the text budget. Keep a private sentinel
// after the version to check that the wire summary never contains it.
func executableFixture(t *testing.T) []byte {
	t.Helper()
	buf := make([]byte, maxFileSize*2)
	write := func(offset int, v any) {
		if _, err := binary.Encode(buf[offset:], binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	h := elf.Header64{Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_AARCH64), Version: 1, Entry: 4096, Ehsize: 64, Shoff: maxFileSize + 1024, Shnum: 3, Shstrndx: 1, Shentsize: 64}
	copy(h.Ident[:], "\x7fELF\x02\x01\x01")
	write(0, h)
	write(int(h.Shoff)+64, elf.Section64{Type: uint32(elf.SHT_STRTAB), Off: 512, Size: 32})
	write(int(h.Shoff)+128, elf.Section64{Type: uint32(elf.SHT_PROGBITS), Flags: 3, Off: 4096, Size: 256, Name: 1})
	copy(buf[512:], "\x00.go.buildinfo\x00")
	copy(buf[4096:], "\xff Go buildinf:\x08\x02")
	copy(buf[4128:], "\x11go1.25.7 SENTINEL")

	return buf
}

// Ensure the selected executable is inspected once after stage and PATH
// resolution, while excluded, symlinked and overridden programs stay unread.
func TestGoExecutable(t *testing.T) {
	files := &observedFS{MapFS: fstest.MapFS{
		"bin/linux/arm64/server": {Data: executableFixture(t)},
		"bin/linux/amd64/server": {Mode: fs.ModeSymlink, Data: []byte("../arm64/server")},
	}}
	in := Input{Context: files, BuildArgs: map[string]string{"TARGETPLATFORM": "linux/arm64"}, Dockerfile: []byte(`FROM alpine AS pick
ARG TARGETPLATFORM
COPY bin/$TARGETPLATFORM/server /staged
FROM alpine
COPY --from=pick /staged /usr/local/bin/app
CMD ["app"]`)}
	in.Processes = [][]string{{"app"}, {"/usr/local/bin/app"}}
	s := analyze(t, in)
	if s.Language != "go" || s.Runtime != "native" || s.Confidence != "high" || !slices.Contains(s.Evidence, "compile_output") || !slices.Equal(files.opened, []string{"bin/linux/arm64/server"}) {
		t.Fatalf("opened %v: %+v", files.opened, s)
	}
	files.opened = nil
	for _, tc := range []struct{ platform, ignore, cmd string }{
		{"linux/arm64", "bin/**", "app"},
		{"linux/amd64", "", "app"},
		{"../../private", "", "app"},
		{"", "", "app"},
		{"linux/arm64", "", "other"},
	} {
		in.BuildArgs["TARGETPLATFORM"] = tc.platform
		in.Excludes = []string{tc.ignore}
		in.Processes = [][]string{{tc.cmd}}
		if s := analyze(t, in); s.Language == "go" || len(files.opened) > 0 {
			t.Fatalf("%+v: %v %+v", tc, files.opened, s)
		}
	}
}

// Ensure malformed headers, impossible offsets, unrelated data and unsupported
// version layouts fail closed, even if the binary contains the Go marker.
func TestInvalidGoELF(t *testing.T) {
	for _, offset := range []int{0, 4, 5, 43, 47, 58, 61, 62, 513, 4096, 4111, 4128, 4129, maxFileSize + 1024 + 128 + 31} {
		b := executableFixture(t)
		b[offset] = 0xff
		if offset == 4096 {
			b[offset] = 0
		}
		if goELF(bytes.NewReader(b), int64(len(b))) {
			t.Fatalf("accepted damaged byte at %d", offset)
		}
	}
}

// Ensure the actual Linux Go test executable has the expected linker format.
func TestLinkedGoELF(t *testing.T) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("requires Linux ELF64")
	}
	name, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !goELF(f, st.Size()) {
		t.Fatal("did not recognize the Go test executable")
	}
}
