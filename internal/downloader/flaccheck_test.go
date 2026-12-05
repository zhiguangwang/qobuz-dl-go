package downloader

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// appendFakeFrame appends a FLAC frame of exactly size bytes to dst: a real
// header (16384 samples, stereo, 16 bit) numbered number, zeros where the
// audio would be, and both checksums right. The check does not decode, so
// that is a valid frame to it. variable numbers the frame by its first
// sample instead of its position.
func appendFakeFrame(dst []byte, number uint64, size int, variable bool) []byte {
	return appendFilledFrame(dst, number, size, variable, 0)
}

// appendFilledFrame is appendFakeFrame with fill where the audio would be,
// so that one track's frames can be told from another's.
func appendFilledFrame(dst []byte, number uint64, size int, variable bool, fill byte) []byte {
	pad := size - frameOverhead(number)
	if pad < 2 {
		panic("fake frame too small for its header")
	}
	return appendFrame(dst, number, variable, bytes.Repeat([]byte{fill}, pad))
}

// frameOverhead is what a frame numbered number takes besides its audio:
// the header with its CRC-8, and the CRC-16.
func frameOverhead(number uint64) int {
	return 4 + len(appendFrameNumber(nil, number)) + 1 + 2
}

// appendFrame appends a frame holding audio as it is given: the header of
// appendFakeFrame before it and the checksum of the whole after it.
func appendFrame(dst []byte, number uint64, variable bool, audio []byte) []byte {
	start := len(dst)
	sync := byte(0xF8)
	if variable {
		sync = 0xF9
	}
	dst = append(dst, 0xFF, sync, 0xE9, 0x18)
	dst = appendFrameNumber(dst, number)
	crc8 := byte(0)
	for _, b := range dst[start:] {
		crc8 = crc8Table[crc8^b]
	}
	dst = append(dst, crc8)
	dst = append(dst, audio...)
	crc16 := uint16(0)
	for _, b := range dst[start:] {
		crc16 = crc16<<8 ^ crc16Table[byte(crc16>>8)^b]
	}
	return binary.BigEndian.AppendUint16(dst, crc16)
}

const fakeBlockSize = 16384 // samples in a frame of appendFakeFrame

// appendFrameNumber codes n the way a frame header does: as UTF-8 would,
// carried on to 7 bytes.
func appendFrameNumber(dst []byte, n uint64) []byte {
	if n < 0x80 {
		return append(dst, byte(n))
	}
	extra := 1 // continuation bytes, 6 bits each; the lead byte holds 6-extra
	for n>>(6*extra) >= 1<<(6-extra) {
		extra++
	}
	dst = append(dst, byte(0xFF<<(7-extra))|byte(n>>(6*extra)))
	for i := extra - 1; i >= 0; i-- {
		dst = append(dst, 0x80|byte(n>>(6*i))&0x3F)
	}
	return dst
}

// fakeStream is a FLAC file of the given frame sizes whose STREAMINFO
// announces the samples they hold, and where its audio starts.
func fakeStream(variable bool, sizes ...int) (file []byte, audioAt int) {
	info := make([]byte, 34)
	// 44.1 kHz, 2 channels, 16 bit, and the total in the low 36 bits.
	binary.BigEndian.PutUint64(info[10:], 44100<<44|1<<41|15<<36|uint64(len(sizes))*fakeBlockSize)
	file = append([]byte("fLaC"), 0x80, 0, 0, 34)
	file = append(file, info...)
	audioAt = len(file)
	for i, size := range sizes {
		number := uint64(i)
		if variable {
			number *= fakeBlockSize
		}
		file = appendFakeFrame(file, number, size, variable)
	}
	return file, audioAt
}

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.flac")
	if err := os.WriteFile(p, data, 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestVerifyFLAC(t *testing.T) {
	// 300 frames: the frame number takes one byte up to 127, two from there.
	sizes := make([]int, 300)
	for i := range sizes {
		sizes[i] = 40 + i%7
	}
	good, audioAt := fakeStream(false, sizes...)
	frame3 := audioAt + sizes[0] + sizes[1] + sizes[2] // where frame 3 starts
	cut := func(from, to int) []byte {
		return append(bytes.Clone(good[:from]), good[to:]...)
	}
	withTotal := func(total uint64) []byte {
		b := bytes.Clone(good)
		packed := binary.BigEndian.Uint64(b[18:26])
		binary.BigEndian.PutUint64(b[18:26], packed&^(1<<36-1)|total)
		return b
	}
	variable, _ := fakeStream(true, sizes...)
	oneFrame, _ := fakeStream(false, 64)
	// One byte more than the check reads looking for a frame's end.
	probe, _ := parseFrameHeader(appendFakeFrame(nil, 0, 64, false))
	tooLong, _ := fakeStream(false, probe.maxSize(16)+maxFrameHeader, 40)

	cases := []struct {
		name string
		data []byte
		want string // part of the error; "" = sound
	}{
		{"sound", good, ""},
		{"sound, numbered by sample", variable, ""},
		{"sound, a single frame", oneFrame, ""},
		{"sound, no total announced", withTotal(0), ""},
		{"cut inside a frame", good[:len(good)-5], "frame 299"},
		{"cut between frames", good[:len(good)-sizes[299]], "holds 4898816 samples, its header announces 4915200"},
		{"a frame missing", cut(frame3, frame3+sizes[3]), "frame 2"},
		{"the first frame missing", cut(audioAt, audioAt+sizes[0]), "no frame 0"},
		{"a frame longer than its samples can take", tooLong, "frame 0"},
		{"bytes missing inside a frame", cut(frame3+10, frame3+20), "frame 3"},
		{"bytes repeated", append(bytes.Clone(good[:frame3+10]), good[frame3:]...), "frame 3"},
		{"more samples than announced", withTotal(299 * fakeBlockSize), "holds 4915200 samples, its header announces 4898816"},
		{"bytes after the last frame", append(bytes.Clone(good), "TAG"...), "frame 299"},
		{"a frame header after the last frame", append(bytes.Clone(good), good[audioAt:audioAt+sizes[0]]...), "frame 299"},
		{"no frames", good[:audioAt], "no audio frames"},
		{"not FLAC", []byte("<html>Service Unavailable</html>"), "not a FLAC file"},
		{"empty", nil, "not a FLAC file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := verifyFLAC(writeTemp(t, c.data))
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("a sound file was refused: %v", err)
			case c.want != "" && !errors.Is(err, errCorruptAudio):
				t.Fatalf("err = %v, want errCorruptAudio", err)
			case c.want != "" && !strings.Contains(err.Error(), c.want):
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}
}

// Every byte of the audio is under a checksum: no single damaged byte may
// pass, wherever it falls — in a header, in the samples, in either CRC, on
// the first frame or the last. One offset can pass by luck; all of them
// cannot.
func TestVerifyFLACCatchesAnyDamagedByte(t *testing.T) {
	for _, variable := range []bool{false, true} {
		good, audioAt := fakeStream(variable, 40, 41, 300, 42, 43)
		for at := audioAt; at < len(good); at++ {
			for _, flip := range []byte{0x01, 0x80, 0xFF} {
				bad := bytes.Clone(good)
				bad[at] ^= flip
				if err := checkFrames(bytes.NewReader(bad[audioAt:]), 0, 16, 5*fakeBlockSize); err == nil {
					t.Fatalf("variable=%v: byte %d of the audio xor %#x passed the check", variable, at-audioAt, flip)
				}
			}
		}
	}
}

// The frame numbers of a real stream outgrow one byte at 128, two at 2048,
// and so on: a parser wrong about any length fails every later frame.
func TestFrameNumberLengths(t *testing.T) {
	for _, n := range []uint64{0, 127, 128, 2047, 2048, 65535, 65536, 1<<21 - 1, 1 << 21, 1<<26 - 1, 1 << 26, 1<<31 - 1, 1 << 31, 1<<36 - 1} {
		variable := n >= 1<<31 // only a sample number is that long
		frame := appendFakeFrame(nil, n, 64, variable)
		h, ok := parseFrameHeader(frame)
		if !ok || h.number != n || h.blockSize != fakeBlockSize || h.channels != 2 || h.depth != 16 {
			t.Errorf("number %d: parsed %+v, ok=%v", n, h, ok)
		}
		if h.size > maxFrameHeader {
			t.Errorf("number %d: header of %d bytes, over maxFrameHeader", n, h.size)
		}
	}
}

// The header's own checksum is what tells a frame header from bytes that
// happen to look like one: no header with a single bit wrong may parse.
func TestParseFrameHeaderRejectsDamage(t *testing.T) {
	for _, n := range []uint64{0, 300, 1 << 20} {
		frame := appendFakeFrame(nil, n, 64, false)
		h, ok := parseFrameHeader(frame)
		if !ok {
			t.Fatalf("number %d: the sound header did not parse", n)
		}
		for at := range h.size {
			for bit := range 8 {
				bad := bytes.Clone(frame)
				bad[at] ^= 1 << bit
				if _, ok := parseFrameHeader(bad); ok {
					t.Errorf("number %d: header parsed with bit %d of byte %d wrong", n, bit, at)
				}
			}
		}
		if _, ok := parseFrameHeader(frame[:h.size-1]); ok {
			t.Errorf("number %d: header parsed without its last byte", n)
		}
	}
}

// The check reads a track through one buffer: what it allocates must not
// grow with the file, pictures included.
func TestVerifyFLACMemoryIndependentOfFileSize(t *testing.T) {
	const frames, frameSize, limit = 512, 32 << 10, 1 << 20 // 16 MB of audio
	info := make([]byte, 34)
	binary.BigEndian.PutUint64(info[10:], 44100<<44|1<<41|15<<36|frames*fakeBlockSize)
	p := filepath.Join(t.TempDir(), "big.flac")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(append([]byte("fLaC"), 0, 0, 0, 34))
	f.Write(info)
	f.Write([]byte{0x86, 0x40, 0, 0}) // PICTURE, last, 4 MB
	f.Write(make([]byte, 4<<20))
	var frame []byte
	for i := range frames {
		frame = appendFakeFrame(frame[:0], uint64(i), frameSize, false)
		f.Write(frame)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var verr error
	got := allocatedBy(func() { verr = verifyFLAC(p) })
	if verr != nil {
		t.Fatal(verr)
	}
	if got > limit {
		t.Errorf("checking a %d MB track allocated %d KB, want under %d KB", frames*frameSize>>20, got>>10, limit>>10)
	}
}

func BenchmarkVerifyFLAC(b *testing.B) {
	const frames, frameSize = 1600, 32 << 10 // 50 MB
	sizes := make([]int, frames)
	for i := range sizes {
		sizes[i] = frameSize
	}
	file, _ := fakeStream(false, sizes...)
	p := filepath.Join(b.TempDir(), "a.flac")
	if err := os.WriteFile(p, file, 0644); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(file)))
	b.ReportAllocs()
	for b.Loop() {
		if err := verifyFLAC(p); err != nil {
			b.Fatal(err)
		}
	}
}
