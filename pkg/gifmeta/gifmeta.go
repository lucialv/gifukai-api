package gifmeta

import (
	"bytes"
	"errors"
	"fmt"
)

var ErrInvalid = errors.New("invalid gif")

// looping lives in these app extensions, everything else is metadata :3
var keepApps = [][]byte{[]byte("NETSCAPE2.0"), []byte("ANIMEXTS1.0")}

func skipSubBlocks(data []byte, i int) (int, error) {
	for {
		if i >= len(data) {
			return 0, fmt.Errorf("%w: truncated", ErrInvalid)
		}
		size := int(data[i])
		i++
		if size == 0 {
			return i, nil
		}
		i += size
	}
}

func colorTableSize(flags byte) int {
	if flags&0x80 == 0 {
		return 0
	}
	return 3 << ((flags & 7) + 1)
}

func commentBlock(text string) []byte {
	out := []byte{0x21, 0xFE}
	for k := 0; k < len(text); k += 255 {
		chunk := text[k:min(k+255, len(text))]
		out = append(out, byte(len(chunk)))
		out = append(out, chunk...)
	}
	return append(out, 0)
}

func Stamp(data []byte, id string) ([]byte, error) {
	if len(data) < 13 || (!bytes.HasPrefix(data, []byte("GIF87a")) && !bytes.HasPrefix(data, []byte("GIF89a"))) {
		return nil, fmt.Errorf("%w: bad header", ErrInvalid)
	}
	i := 13 + colorTableSize(data[10])
	if i > len(data) {
		return nil, fmt.Errorf("%w: truncated", ErrInvalid)
	}
	// the comment extension needs 89a
	out := make([]byte, 0, len(data)+64)
	out = append(out, "GIF89a"...)
	out = append(out, data[6:i]...)

	stamped := false
	putStamp := func() {
		if !stamped {
			out = append(out, commentBlock("gifukai-gif-"+id)...)
			stamped = true
		}
	}

	for i < len(data) {
		switch data[i] {
		case 0x3B:
			putStamp()
			return append(out, 0x3B), nil
		case 0x2C:
			putStamp()
			if i+10 > len(data) {
				return nil, fmt.Errorf("%w: truncated", ErrInvalid)
			}
			j := i + 10 + colorTableSize(data[i+9])
			end, err := skipSubBlocks(data, j+1)
			if err != nil {
				return nil, err
			}
			out = append(out, data[i:end]...)
			i = end
		case 0x21:
			if i+2 > len(data) {
				return nil, fmt.Errorf("%w: truncated", ErrInvalid)
			}
			label := data[i+1]
			end, err := skipSubBlocks(data, i+2)
			if err != nil {
				return nil, err
			}
			switch label {
			case 0xF9:
				// never wedge the comment between a frame and its timing ^^
				putStamp()
				out = append(out, data[i:end]...)
			case 0xFF:
				if data[i+2] == 11 && i+14 <= len(data) && isKeptApp(data[i+3:i+14]) {
					out = append(out, data[i:end]...)
					putStamp()
				}
			}
			i = end
		default:
			return nil, fmt.Errorf("%w: unexpected block 0x%02x", ErrInvalid, data[i])
		}
	}
	putStamp()
	return append(out, 0x3B), nil
}

func isKeptApp(id []byte) bool {
	for _, k := range keepApps {
		if bytes.Equal(id, k) {
			return true
		}
	}
	return false
}
