package downloader

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
)

// errCorruptAudio is a download that arrived in full — the byte count added
// up — and still is not the FLAC stream it should be: a splice from a bad
// resume, an error page, a file cut where no length was announced. Qobuz
// sends no checksum to compare against (the CDN's ETag is not a hash of the
// file, and STREAMINFO's MD5 is left at zero), so the stream's own frame
// checksums are the only witness there is.
var errCorruptAudio = errors.New("the audio failed its integrity check")

// verifyFLAC checks every audio frame of the FLAC file at path without
// decoding it: each frame header against its CRC-8, each whole frame against
// its CRC-16, the frames' numbering for gaps, and the samples they add up to
// against the total STREAMINFO announces. It reads the file once, through a
// buffer the size of a few frames.
//
// It says the file is consistent with itself, not that it is the right
// track: another valid FLAC passes.
func verifyFLAC(path string) error {
	if err := checkFLAC(path); err != nil {
		return fmt.Errorf("%w: %w", errCorruptAudio, err)
	}
	return nil
}

func checkFLAC(path string) error {
	// Pictures are megabytes the check has no use for.
	blocks, audioAt, err := readFLACBlocks(path, typePicture)
	if err != nil {
		return err
	}
	if len(blocks) == 0 || blocks[0].blockType != typeStreamInfo || len(blocks[0].data) != 34 {
		return errors.New("no STREAMINFO block")
	}
	// 20 bits of sample rate, 3 of channels, 5 of bit depth, 36 of total samples.
	packed := binary.BigEndian.Uint64(blocks[0].data[10:18])
	depth, total := int(packed>>36&31)+1, packed&(1<<36-1)

	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(audioAt, io.SeekStart); err != nil {
		return err
	}
	return checkFrames(f, audioAt, depth, total)
}

// checkFrames walks the frames r holds from its first byte to its last. at
// is where r starts in the file, for the messages; depth is STREAMINFO's bit
// depth, for the frames that refer to it, and total its sample count, 0 when
// it announces none.
//
// A frame does not state its length. Its end is the first place where the
// CRC-16 of everything since its start is zero — a CRC run over data and
// then over that data's own checksum comes out zero — and where the next
// frame header starts, or the file ends. A damaged frame has no such place
// within the size a frame can reach, and that is how it is told.
func checkFrames(r io.Reader, at int64, depth int, total uint64) error {
	fr := frameReader{r: r, buf: make([]byte, 256<<10)}
	var index, samples uint64
	for ; ; index++ {
		w, err := fr.window(maxFrameHeader)
		if err != nil {
			return err
		}
		if len(w) == 0 {
			break
		}
		h, ok := parseFrameHeader(w)
		if !ok || !h.follows(index, samples) {
			return fmt.Errorf("no frame %d where it should start, at byte %d", index, at)
		}
		if w, err = fr.window(h.maxSize(depth) + maxFrameHeader); err != nil {
			return err
		}
		size, err := frameEnd(w, h, index+1, samples+uint64(h.blockSize), fr.endsWith(w))
		if err != nil {
			return fmt.Errorf("frame %d, at byte %d, %w", index, at, err)
		}
		fr.skip(size)
		at += int64(size)
		samples += uint64(h.blockSize)
	}
	if index == 0 {
		return errors.New("no audio frames")
	}
	if total != 0 && samples != total {
		return fmt.Errorf("it holds %d samples, its header announces %d", samples, total)
	}
	return nil
}

var errChecksum = errors.New("fails its checksum")

// frameEnd returns the size of the frame at the start of w, whose header is
// h, or why w holds no end for it. The frame after it must be numbered
// nextIndex, or start at sample nextSample; last says the file ends with w.
func frameEnd(w []byte, h frameHeader, nextIndex, nextSample uint64, last bool) (int, error) {
	// A frame holds at least one byte per channel after the header, then
	// its two checksum bytes.
	shortest := h.size + h.channels + 2
	if len(w) < shortest {
		return 0, errChecksum
	}
	crc := uint16(0)
	for _, b := range w[:shortest] {
		crc = crc<<8 ^ crc16Table[byte(crc>>8)^b]
	}
	for i := shortest; i < len(w); i++ {
		if crc == 0 {
			if next, ok := parseFrameHeader(w[i:]); ok {
				// A frame header right where the checksum closes is no
				// accident, so a wrong number is a frame gone or repeated.
				// Reading on instead would find the checksum closing again
				// at every later frame, and take the last one for this
				// frame's end.
				if !next.follows(nextIndex, nextSample) {
					return 0, errors.New("is followed by a frame out of sequence")
				}
				return i, nil
			}
		}
		crc = crc<<8 ^ crc16Table[byte(crc>>8)^w[i]]
	}
	if crc == 0 && last {
		return len(w), nil
	}
	return 0, errChecksum
}

// maxFrameHeader is the longest a frame header gets: 4 fixed bytes, 7 of
// sample number, 2 of block size, 2 of sample rate and the CRC-8.
const maxFrameHeader = 16

// frameHeader is what the check needs from a frame header.
type frameHeader struct {
	size      int // bytes the header takes, CRC-8 included
	blockSize int // samples per channel in the frame
	channels  int
	depth     int    // bits per sample; 0 when the header defers to STREAMINFO
	variable  bool   // number counts samples, not frames
	number    uint64 // the frame's number, or its first sample's
}

// follows reports whether the frame is the one expected next: the index-th
// of the stream, starting at the given sample.
func (h frameHeader) follows(index, sample uint64) bool {
	if h.variable {
		return h.number == sample
	}
	return h.number == index
}

// maxSize bounds the frame's length in bytes: twice what its samples take
// stored as they are, which is what an encoder falls back to when
// compression does not pay. The margin costs nothing on a sound file, and a
// damaged one fails either way.
func (h frameHeader) maxSize(streamDepth int) int {
	depth := h.depth
	if depth == 0 {
		depth = streamDepth
	}
	// One more bit per sample: a side channel carries a difference.
	verbatim := maxFrameHeader + h.channels*(8+(h.blockSize*(depth+1)+7)/8) + 2
	return 2 * verbatim
}

// parseFrameHeader reads the frame header at the start of b. It reports
// false for anything that is not one: a missing sync code, a reserved value,
// a wrong CRC-8, or fewer bytes than the header announces.
func parseFrameHeader(b []byte) (frameHeader, bool) {
	var h frameHeader
	// 14 bits of sync code and a reserved zero, then the blocking strategy.
	if len(b) < 6 || b[0] != 0xFF || b[1]&0xFE != 0xF8 {
		return h, false
	}
	h.variable = b[1]&1 != 0
	sizeCode, rateCode := b[2]>>4, b[2]&0x0F
	chanCode, depthCode := b[3]>>4, b[3]>>1&7
	if sizeCode == 0 || rateCode == 15 || chanCode > 10 || depthCode == 3 || b[3]&1 != 0 {
		return h, false
	}
	h.channels = 2 // 8 to 10: a stereo pair stored as one channel and a difference
	if chanCode < 8 {
		h.channels = int(chanCode) + 1
	}
	h.depth = [8]int{0, 8, 12, 0, 16, 20, 24, 32}[depthCode]

	// The number is coded like UTF-8, extended to 7 bytes: the count of
	// leading ones in the first byte is the count of bytes.
	n := 5
	switch ones := bits.LeadingZeros8(^b[4]); {
	case ones == 0:
		h.number = uint64(b[4])
	case ones == 1 || ones == 8, ones == 7 && !h.variable: // a frame number has 31 bits
		return h, false
	default:
		h.number = uint64(b[4]) & (0x7F >> ones)
		for ; n < 4+ones; n++ {
			if n >= len(b) || b[n]&0xC0 != 0x80 {
				return h, false
			}
			h.number = h.number<<6 | uint64(b[n]&0x3F)
		}
	}

	// What the codes could not hold follows the number: the block size
	// first, then the sample rate, which the check has no use for.
	sizeBytes := 0
	switch sizeCode {
	case 6:
		sizeBytes = 1
	case 7:
		sizeBytes = 2
	}
	rateBytes := 0
	switch rateCode {
	case 12:
		rateBytes = 1
	case 13, 14:
		rateBytes = 2
	}
	if len(b) < n+sizeBytes+rateBytes+1 {
		return h, false
	}
	switch {
	case sizeCode == 1:
		h.blockSize = 192
	case sizeCode <= 5:
		h.blockSize = 576 << (sizeCode - 2)
	case sizeCode == 6:
		h.blockSize = int(b[n]) + 1
	case sizeCode == 7:
		h.blockSize = int(binary.BigEndian.Uint16(b[n:])) + 1
	default:
		h.blockSize = 256 << (sizeCode - 8)
	}
	n += sizeBytes + rateBytes

	crc := byte(0)
	for _, c := range b[:n] {
		crc = crc8Table[crc^c]
	}
	if crc != b[n] {
		return h, false
	}
	h.size = n + 1
	return h, true
}

// frameReader hands out the bytes of r from the current frame on, keeping
// only what the frame in hand needs.
type frameReader struct {
	r      io.Reader
	buf    []byte
	lo, hi int // buf[lo:hi] is read and not yet skipped
	eof    bool
}

// window returns the next n bytes without consuming them, or all that are
// left when the file ends sooner.
func (fr *frameReader) window(n int) ([]byte, error) {
	if fr.hi-fr.lo < n && !fr.eof {
		if fr.lo+n > len(fr.buf) {
			to := fr.buf
			if n > len(to) {
				to = make([]byte, 2*n)
			}
			fr.hi = copy(to, fr.buf[fr.lo:fr.hi])
			fr.lo, fr.buf = 0, to
		}
		for fr.hi-fr.lo < n && !fr.eof {
			k, err := fr.r.Read(fr.buf[fr.hi:])
			fr.hi += k
			if err == io.EOF {
				fr.eof = true
			} else if err != nil {
				return nil, err
			}
		}
	}
	return fr.buf[fr.lo:min(fr.hi, fr.lo+n)], nil
}

// endsWith reports whether w, as window returned it, runs to the end of the
// file.
func (fr *frameReader) endsWith(w []byte) bool {
	return fr.eof && len(w) == fr.hi-fr.lo
}

func (fr *frameReader) skip(n int) { fr.lo += n }

// FLAC's two checksums, both with a zero start value and the most
// significant bit first: x^8+x^2+x+1 for the header, x^16+x^15+x^2+1 for
// the frame.
var (
	crc8Table  = makeCRC8Table(0x07)
	crc16Table = makeCRC16Table(0x8005)
)

func makeCRC8Table(poly byte) (t [256]byte) {
	for i := range t {
		c := byte(i)
		for range 8 {
			if c&0x80 != 0 {
				c = c<<1 ^ poly
			} else {
				c <<= 1
			}
		}
		t[i] = c
	}
	return t
}

func makeCRC16Table(poly uint16) (t [256]uint16) {
	for i := range t {
		c := uint16(i) << 8
		for range 8 {
			if c&0x8000 != 0 {
				c = c<<1 ^ poly
			} else {
				c <<= 1
			}
		}
		t[i] = c
	}
	return t
}
