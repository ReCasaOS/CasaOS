package service

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/bodgit/sevenzip"
	"github.com/ulikunitz/xz/lzma"
)

// lzma2Of is data compressed as raw LZMA2 with a 4 KiB dictionary, property byte 0.
func lzma2Of(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := lzma.Writer2Config{DictCap: 4 << 10}.NewWriter2(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// sevenZipOf is a 7z of one file, name, its content one LZMA2 stream: forged here, the 7z tool
// is not free to run in tests. Sizes stay under 128 bytes, one byte each in 7z's numbers.
func sevenZipOf(t *testing.T, name string, data, packed []byte) []byte {
	t.Helper()
	if len(packed) >= 0x80 || len(data) >= 0x80 {
		t.Fatal("keep the forged 7z small")
	}
	var names []byte
	for _, u := range utf16.Encode([]rune(name)) {
		names = binary.LittleEndian.AppendUint16(names, u)
	}
	names = append(names, 0, 0)
	crc := binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(data))
	header := []byte{
		0x01,                                            // header
		0x04,                                            // main streams
		0x06, 0x00, 0x01, 0x09, byte(len(packed)), 0x00, // pack info: at 0, one stream of that size
		0x07, 0x0b, 0x01, 0x00, // unpack info: one folder, not external
		0x01, 0x21, 0x21, 0x01, 0x00, // one coder: id 0x21 (LZMA2), one property byte, 0
		0x0c, byte(len(data)), // its unpacked size
		0x0a, 0x01, // its CRC, defined
	}
	header = append(header, crc...)
	header = append(header, 0x00, // end of unpack info
		0x00,       // end of main streams
		0x05, 0x01, // files: one
		0x11, byte(1+len(names)), 0x00) // names, not external
	header = append(header, names...)
	header = append(header, 0x00, 0x00) // end of files, end of header

	start := make([]byte, 20)
	binary.LittleEndian.PutUint64(start[0:], uint64(len(packed)))
	binary.LittleEndian.PutUint64(start[8:], uint64(len(header)))
	binary.LittleEndian.PutUint32(start[16:], crc32.ChecksumIEEE(header))
	out := []byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c, 0, 4}
	out = binary.LittleEndian.AppendUint32(out, crc32.ChecksumIEEE(start))
	out = append(out, start...)
	out = append(out, packed...)
	return append(out, header...)
}

// The bounded LZMA2 decoder, the default method of 7-Zip, reads what LZMA2 wrote; a property
// past the bound or past the format is refused; and a real 7z goes through it from end to end.
func TestTheBoundedLZMA2DecoderReadsA7z(t *testing.T) {
	data := []byte(strings.Repeat("seven zip, lzma2. ", 5))
	packed := lzma2Of(t, data)

	r, err := boundedLZMA2([]byte{0}, uint64(len(data)), []io.ReadCloser{io.NopCloser(bytes.NewReader(packed))})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, data) {
		t.Errorf("decoded %q %v", got, err)
	}
	r.Close()

	// 18 is 2 << 20, 2 MiB: past a bound of 1 MiB
	was := maxDictionary
	t.Cleanup(func() { maxDictionary = was })
	maxDictionary = 1 << 20
	if _, err := boundedLZMA2([]byte{18}, 0, []io.ReadCloser{io.NopCloser(bytes.NewReader(packed))}); !errors.Is(err, errDictionaryTooBig) {
		t.Errorf("a 2 MiB dictionary past 1 MiB: %v", err)
	}
	maxDictionary = was
	for _, p := range []byte{40, 41} { // 40 is 4 GiB, past the bound; 41 is no LZMA2 property
		if _, err := boundedLZMA2([]byte{p}, 0, []io.ReadCloser{io.NopCloser(bytes.NewReader(packed))}); err == nil {
			t.Errorf("property %d taken", p)
		}
	}

	archive := sevenZipOf(t, "a.txt", data, packed)
	zr, err := sevenzip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 1 || zr.File[0].Name != "a.txt" {
		t.Fatalf("files %v", zr.File)
	}
	f, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, data) {
		t.Errorf("the 7z gave %q %v", got, err)
	}
	maxDictionary = 1 << 10 // below its 4 KiB dictionary: refused through bodgit too
	zr, err = sevenzip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err == nil {
		var f io.ReadCloser
		if f, err = zr.File[0].Open(); err == nil {
			_, err = io.ReadAll(f)
			f.Close()
		}
	}
	if err == nil || !strings.Contains(err.Error(), "dictionary") {
		t.Errorf("a 7z past the bound: %v", err)
	}
}
