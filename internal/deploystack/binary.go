package deploystack

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"go/version"
	"io"
)

// Fly images use Linux executables. Read just the ELF64 section table,
// section names and the inline version header written by Go 1.18+. Avoid
// parsing untrusted variable-size module metadata or reading the whole file.
func goELF(r io.ReaderAt, size int64) bool {
	const maxSections = 512
	const maxNames = 16 << 10
	var h elf.Header64
	order := binary.LittleEndian
	if binary.Read(io.NewSectionReader(r, 0, 64), order, &h) != nil ||
		string(h.Ident[:4]) != elf.ELFMAG || h.Ident[elf.EI_CLASS] != byte(elf.ELFCLASS64) ||
		h.Ident[elf.EI_DATA] != byte(elf.ELFDATA2LSB) || h.Type != uint16(elf.ET_EXEC) && h.Type != uint16(elf.ET_DYN) ||
		h.Entry == 0 || h.Shentsize != 64 || h.Shnum > maxSections || h.Shstrndx >= h.Shnum ||
		size < 64 || h.Shoff > uint64(size) || uint64(h.Shnum)*64 > uint64(size)-h.Shoff {
		return false
	}
	sections := make([]elf.Section64, h.Shnum)
	if binary.Read(io.NewSectionReader(r, int64(h.Shoff), int64(h.Shnum)*64), order, sections) != nil {
		return false
	}
	names := sections[h.Shstrndx]
	if names.Type != uint32(elf.SHT_STRTAB) || names.Size > maxNames || names.Off > uint64(size) || names.Size > uint64(size)-names.Off {
		return false
	}
	table := make([]byte, names.Size)
	if _, err := r.ReadAt(table, int64(names.Off)); err != nil {
		return false
	}
	for _, s := range sections {
		if s.Name >= uint32(len(table)) || !bytes.HasPrefix(table[s.Name:], []byte(".go.buildinfo\x00")) {
			continue
		}
		var buf [128]byte
		if s.Type != uint32(elf.SHT_PROGBITS) || s.Flags != uint64(elf.SHF_WRITE|elf.SHF_ALLOC) ||
			s.Off > uint64(size) || s.Size > uint64(size)-s.Off || s.Size < 34 {
			return false
		}
		header := buf[:min(s.Size, uint64(len(buf)))]
		if _, err := r.ReadAt(header, int64(s.Off)); err != nil || string(header[:16]) != "\xff Go buildinf:\x08\x02" {
			return false
		}
		length, n := binary.Uvarint(header[32:])

		if n <= 0 || length > uint64(len(header)-32-n) {
			return false
		}
		// Some toolchains append experiment or vendor details.
		token, _, _ := bytes.Cut(header[32+n:32+n+int(length)], []byte(" "))

		return version.IsValid(string(token))
	}

	return false
}
